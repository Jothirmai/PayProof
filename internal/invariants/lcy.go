package invariants

import (
	"encoding/hex"
	"encoding/json"
	"intentguard.ai/internal/trace"
	"strings"
	"time"

	"intentguard.ai/internal/provider"
)

// ---- Lifecycle invariants (LCY-01..18) ----

// LCY01: Legal transitions — merchant's view follows only provider-allowed transitions.
type LCY01 struct{}

func NewLCY01() *LCY01        { return &LCY01{} }
func (l *LCY01) ID() string   { return "LCY-01" }
func (l *LCY01) Name() string { return "Legal transitions" }
func (l *LCY01) Check(events []trace.Event, ctx CheckContext) []Violation {
	findings := checkManagedPaymentHistory(l, events)
	for _, event := range events {
		if event.EventType != trace.EventPaymentState {
			continue
		}
		switch event.Status {
		case "", "unobserved", "pending", "processing":
		case "payment_failed", "succeeded", "canceled":
			var p struct {
				Cancellation string `json:"authenticated_cancellation_observation"`
				SignedCause  *bool  `json:"signed_cause_matches"`
			}
			err := json.Unmarshal(event.PayloadRedacted, &p)
			finding := Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq}}
			switch {
			case err == nil && event.Status == "canceled" && event.ProviderEventID == "" && p.Cancellation != "":
				continue
			case err != nil || event.ProviderEventID == "" || p.SignedCause == nil:
				finding.Severity, finding.Explanation = "indeterminate", "state lacks a retained authenticated Stripe observation"
			case !*p.SignedCause:
				finding.Severity, finding.Explanation = "error", "signed Stripe observation does not match the state, payment, account, or currency"
			default:
				continue
			}
			findings = append(findings, finding)
		default:
			findings = append(findings, Violation{InvariantID: l.ID(), InvariantName: l.Name(),
				EventRefs: []int64{event.Seq}, Severity: "error", Explanation: "unknown state in the managed Stripe lifecycle"})
		}
	}
	return findings
}

// LCY02: No early fulfillment — fulfillment never before provider state shows success.
type LCY02 struct{}

func NewLCY02() *LCY02        { return &LCY02{} }
func (l *LCY02) ID() string   { return "LCY-02" }
func (l *LCY02) Name() string { return "No early fulfillment" }
func (l *LCY02) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	confirmed := make(map[string]bool)
	seen := make(map[[3]string]int64)
	for _, evt := range events {
		if evt.EventType == trace.EventProvisionalGrant || evt.EventType == trace.EventOrdinaryFulfillment {
			check := checkOrdinaryFulfillment
			if evt.EventType == trace.EventProvisionalGrant {
				check = checkProvisionalGrant
			}
			if finding := check(l, evt); finding != nil {
				violations = append(violations, *finding)
			}
			var p struct {
				Key string `json:"effect_key"`
			}
			if json.Unmarshal(evt.PayloadRedacted, &p) == nil && evt.LogicalPurchaseID != "" && p.Key != "" {
				key := [3]string{evt.EventType, evt.LogicalPurchaseID, p.Key}
				if prior, ok := seen[key]; ok {
					violations = append(violations, Violation{InvariantID: l.ID(), InvariantName: l.Name(), Severity: "error",
						Explanation: "fulfillment effect identity appears more than once", EventRefs: []int64{prior, evt.Seq}})
				} else {
					seen[key] = evt.Seq
				}
			}
			continue
		}
		ref := evt.ProviderObjectRef
		if ref == "" {
			continue
		}
		if evt.EventType == trace.EventPaymentConfirm && evt.Status == "succeeded" &&
			(evt.Origin == trace.OriginStripeSandbox || evt.Origin == trace.OriginLocalSimulation) {
			confirmed[ref] = true
		}
		if evt.EventType == trace.EventFulfillmentEffect && !confirmed[ref] {
			violations = append(violations, Violation{
				InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{evt.Seq},
				Explanation: "Fulfillment precedes recorded payment success", Severity: "error",
			})
		}
	}
	return violations
}

func checkOrdinaryFulfillment(inv Invariant, event trace.Event) *Violation {
	var e struct {
		Approval      string    `json:"approval_id"`
		Account       string    `json:"account"`
		Mode          string    `json:"mode"`
		Effect        string    `json:"effect"`
		Key           string    `json:"effect_key"`
		ProviderState string    `json:"provider_state"`
		AuthorizedAt  time.Time `json:"authorized_at"`
		EffectAt      time.Time `json:"effect_at"`
		Valid         *bool     `json:"capture_valid"`
	}
	finding := &Violation{InvariantID: inv.ID(), InvariantName: inv.Name(), EventRefs: []int64{event.Seq}}
	if json.Unmarshal(event.PayloadRedacted, &e) != nil || event.ProviderObjectRef == "" || event.ProviderEventID == "" ||
		event.LogicalPurchaseID == "" || e.Approval == "" || e.Account == "" || e.Effect == "" || e.Key == "" || e.AuthorizedAt.IsZero() || e.Valid == nil {
		finding.Severity, finding.Explanation = "indeterminate", "ordinary fulfillment lacks retained capture authorization"
		return finding
	}
	purchase := event.LogicalPurchaseID
	keys := map[string]string{"receipt": "purchase_receipt", "entitlement": "entitlement:" + purchase, "inventory": "inventory:consume:" + purchase, "external_grant": "fulfillment:grant:" + purchase}
	keyMatches := keys[e.Effect] == e.Key || (e.Effect == "item" && strings.HasPrefix(e.Key, "entitlement-item:"+purchase+":"))
	if !*e.Valid || e.Mode != "post_capture" || e.ProviderState != "succeeded" || !keyMatches ||
		(!e.EffectAt.IsZero() && e.EffectAt.Before(e.AuthorizedAt)) {
		finding.Severity, finding.Explanation = "error", "ordinary fulfillment conflicts with its capture authorization"
		return finding
	}
	return nil
}

func checkProvisionalGrant(inv Invariant, event trace.Event) *Violation {
	var e struct {
		Approval      string    `json:"approval_id"`
		Account       string    `json:"account"`
		Attempt       string    `json:"dispatch_attempt_id"`
		ProviderState string    `json:"provider_state"`
		SafeMode      string    `json:"safe_mode"`
		Effect        string    `json:"effect"`
		Destination   string    `json:"destination"`
		Key           string    `json:"effect_key"`
		AuthorizedAt  time.Time `json:"authorized_at"`
		ConfirmedAt   time.Time `json:"confirmed_at"`
		BindingsValid *bool     `json:"bindings_valid"`
	}
	finding := &Violation{InvariantID: inv.ID(), InvariantName: inv.Name(), EventRefs: []int64{event.Seq}}
	if json.Unmarshal(event.PayloadRedacted, &e) != nil || event.ProviderObjectRef == "" || event.LogicalPurchaseID == "" ||
		e.Approval == "" || e.Account == "" || e.Attempt == "" || e.SafeMode == "" || e.Effect == "" || e.Destination == "" ||
		e.ProviderState == "" || e.Key == "" || e.BindingsValid == nil || e.AuthorizedAt.IsZero() || e.ConfirmedAt.IsZero() {
		finding.Severity, finding.Explanation = "indeterminate", "provisional entitlement lacks retained authorization or provider evidence"
		return finding
	}
	safe := (e.ProviderState == "requires_capture" && e.SafeMode == "operator_reference_pre_capture") ||
		(e.ProviderState == "processing" && e.SafeMode == "operator_sandbox_debit_processing")
	if !*e.BindingsValid || e.AuthorizedAt.Before(e.ConfirmedAt) || !safe || e.Effect != "grant_provisional_entitlement" ||
		e.Destination != "postgres_reference_entitlements" || e.Key != "grant-provisional-entitlement:"+event.LogicalPurchaseID {
		finding.Severity, finding.Explanation = "error", "provisional effect does not match its authorized payment, time or destination"
		return finding
	}
	return nil
}

// LCY03: Exactly-once effect — at most one fulfillment effect per payment.
type LCY03 struct{}

func NewLCY03() *LCY03        { return &LCY03{} }
func (l *LCY03) ID() string   { return "LCY-03" }
func (l *LCY03) Name() string { return "Exactly-once effect" }
func (l *LCY03) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	effects := make(map[string][]int64)
	var refs []string
	for _, evt := range events {
		if evt.EventType != trace.EventFulfillmentEffect {
			continue
		}
		ref := evt.ProviderObjectRef
		if len(effects[ref]) == 0 {
			refs = append(refs, ref)
		}
		effects[ref] = append(effects[ref], evt.Seq)
	}
	maxEffects := 1
	if ctx.Intent != nil && ctx.Intent.Fulfillment.MaxEffectsPerPayment > 0 {
		maxEffects = ctx.Intent.Fulfillment.MaxEffectsPerPayment
	}
	for _, ref := range refs {
		if len(effects[ref]) > maxEffects {
			violations = append(violations, Violation{
				InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: effects[ref],
				Explanation: "Payment exceeds the permitted fulfillment effect count", Severity: "error",
			})
		}
	}
	return violations
}

// LCY04: Duplicate events — same event id again produces no additional business effect.
type LCY04 struct{}

func NewLCY04() *LCY04        { return &LCY04{} }
func (l *LCY04) ID() string   { return "LCY-04" }
func (l *LCY04) Name() string { return "Duplicate events" }
func (l *LCY04) Check(events []trace.Event, ctx CheckContext) []Violation {
	type effectIdentity struct{ event, account, purchase, key string }
	applied := make(map[effectIdentity]int64)
	var out []Violation
	for _, event := range events {
		identity := effectIdentity{event: event.ProviderEventID}
		switch event.EventType {
		case trace.EventFulfillmentEffect:
			if identity.event == "" {
				continue
			}
		case trace.EventOrdinaryFulfillment:
			var effect struct {
				Account string `json:"account"`
				Key     string `json:"effect_key"`
			}
			if json.Unmarshal(event.PayloadRedacted, &effect) != nil || effect.Account == "" || effect.Key == "" ||
				event.LogicalPurchaseID == "" || identity.event == "" {
				out = append(out, Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq},
					Explanation: "ordinary effect lacks its provider delivery or effect identity", Severity: "indeterminate"})
				continue
			}
			identity.account, identity.purchase, identity.key = effect.Account, event.LogicalPurchaseID, effect.Key
		default:
			continue
		}
		if prior, ok := applied[identity]; ok {
			out = append(out, Violation{InvariantID: l.ID(), InvariantName: l.Name(),
				EventRefs: []int64{prior, event.Seq}, Explanation: "one provider event applied the same fulfillment effect more than once", Severity: "error"})
		} else {
			applied[identity] = event.Seq
		}
	}
	return out
}

// LCY05: Order independence — final merchant state identical across delivery orders.
type LCY05 struct{}

func NewLCY05() *LCY05        { return &LCY05{} }
func (l *LCY05) ID() string   { return "LCY-05" }
func (l *LCY05) Name() string { return "Order independence" }
func (l *LCY05) Check(events []trace.Event, ctx CheckContext) []Violation {
	type observation struct {
		digest string
		seq    int64
	}
	type fixture struct {
		seen   map[string]bool
		first  observation
		window int64
	}
	fixtures := map[[2]string]fixture{}
	var fixtureOrder [][2]string
	var findings []Violation
	add := func(severity, explanation string, refs ...int64) {
		findings = append(findings, Violation{InvariantID: l.ID(), InvariantName: l.Name(), Severity: severity, Explanation: explanation, EventRefs: refs})
	}
	for _, event := range events {
		if event.EventType != trace.EventOrderReplaySnapshot {
			continue
		}
		var p struct {
			Schedule string `json:"delivery_order"`
			Inputs   string `json:"input_sha256"`
			State    string `json:"state_sha256"`
			WindowMS int64  `json:"window_ms"`
			Elapsed  *int64 `json:"elapsed_ms"`
			Drained  *bool  `json:"closed_fixture_drained"`
		}
		if json.Unmarshal(event.PayloadRedacted, &p) != nil || event.LogicalPurchaseID == "" ||
			p.Schedule == "" || !isSHA256Digest(p.Inputs) || !isSHA256Digest(p.State) ||
			p.Drained == nil || !*p.Drained || p.Elapsed == nil || *p.Elapsed < 0 || p.WindowMS <= 0 || *p.Elapsed >= p.WindowMS {
			add("indeterminate", "delivery order has no completed snapshot within the declared closed-fixture window", event.Seq)
			continue
		}
		key := [2]string{event.LogicalPurchaseID, p.Inputs}
		f, ok := fixtures[key]
		if !ok {
			f = fixture{seen: map[string]bool{}, first: observation{p.State, event.Seq}, window: p.WindowMS}
			fixtureOrder = append(fixtureOrder, key)
		}
		if p.WindowMS != f.window {
			add("indeterminate", "orders were observed under different convergence windows", f.first.seq, event.Seq)
			continue
		}
		if p.State != f.first.digest {
			add("error", "identical inputs yielded different final merchant state", f.first.seq, event.Seq)
		}
		f.seen[p.Schedule] = true
		fixtures[key] = f
	}
	for _, key := range fixtureOrder {
		f := fixtures[key]
		if len(f.seen) < 2 {
			add("indeterminate", "fewer than two distinct delivery orders completed within the window", f.first.seq)
		}
	}
	return findings
}

func isSHA256Digest(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// LCY06: Terminal monotonicity — terminal state never regressed by later/stale event.
type LCY06 struct{}

func NewLCY06() *LCY06        { return &LCY06{} }
func (l *LCY06) ID() string   { return "LCY-06" }
func (l *LCY06) Name() string { return "Terminal monotonicity" }
func (l *LCY06) Check(events []trace.Event, ctx CheckContext) []Violation {
	return checkManagedPaymentHistory(l, events)
}

func checkManagedPaymentHistory(inv Invariant, events []trace.Event) []Violation {
	type identity struct{ account, payment string }
	type observation struct {
		state string
		seq   int64
	}
	last := map[identity]observation{}
	var findings []Violation
	for _, event := range events {
		if event.EventType != trace.EventPaymentState {
			continue
		}
		var p struct {
			Account  string `json:"account"`
			Previous string `json:"previous_state"`
		}
		finding := Violation{InvariantID: inv.ID(), InvariantName: inv.Name(), EventRefs: []int64{event.Seq}}
		if json.Unmarshal(event.PayloadRedacted, &p) != nil || p.Account == "" || event.ProviderObjectRef == "" || event.Status == "unobserved" || event.Status == "" {
			finding.Severity, finding.Explanation = "indeterminate", "payment state or scoped identity is missing"
			findings = append(findings, finding)
			continue
		}
		key := identity{p.Account, event.ProviderObjectRef}
		prior, seen := last[key]
		if p.Previous == "" && !seen {
			p.Previous = event.Status
		}
		terminalChanged := func(state string) bool { return (state == "succeeded" || state == "canceled") && state != event.Status }
		if terminalChanged(prior.state) || terminalChanged(p.Previous) {
			finding.Severity, finding.Explanation = "error", "managed payment regressed from a terminal state"
			if seen {
				finding.EventRefs = []int64{prior.seq, event.Seq}
			}
			findings = append(findings, finding)
		} else if (seen && prior.state != p.Previous) || (!seen && p.Previous != event.Status) {
			finding.Severity, finding.Explanation = "indeterminate", "managed payment state history has a gap"
			findings = append(findings, finding)
		}
		last[key] = observation{event.Status, event.Seq}
	}
	return findings
}

// LCY07: Retry safety — retries reuse same idempotency key, at most one provider object.
type LCY07 struct{}

func NewLCY07() *LCY07        { return &LCY07{} }
func (l *LCY07) ID() string   { return "LCY-07" }
func (l *LCY07) Name() string { return "Retry safety" }
func (l *LCY07) Check(events []trace.Event, ctx CheckContext) []Violation {
	findings := checkCheckoutRecovery(l, events, false)
	type dispatchIdentity struct {
		Payment, Account, Approval, RequestKey, Quote string
		Amount                                        int64
	}
	type priorDispatch struct {
		identity dispatchIdentity
		seq      int64
	}
	previous := map[[2]string]priorDispatch{}
	for _, event := range events {
		if event.Origin != trace.OriginMerchantObservation ||
			(event.EventType != trace.EventPaymentConfirm && event.EventType != trace.EventPaymentCapture) {
			continue
		}
		var p struct {
			Phase      string `json:"phase"`
			Account    string `json:"account"`
			Approval   string `json:"approval_id"`
			RequestKey string `json:"request_key_sha256"`
			Quote      string `json:"dispatch_fingerprint"`
			Amount     int64  `json:"dispatch_amount_minor"`
		}
		if json.Unmarshal(event.PayloadRedacted, &p) != nil {
			continue
		}
		switch p.Phase {
		case "prepared", "authorized", "transport_gate", "request_written", "provider_confirmed", "blocked", "outcome_uncertain", "historical_unknown":
		default:
			continue
		}
		digest, err := hex.DecodeString(p.RequestKey)
		finding := Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq}}
		if err != nil || len(digest) != 32 || p.Account == "" || p.Approval == "" || p.Quote == "" ||
			p.Amount <= 0 || event.ProviderObjectRef == "" || event.LogicalPurchaseID == "" {
			finding.Severity, finding.Explanation = "indeterminate", "dispatch lacks its retained key or payment binding"
			findings = append(findings, finding)
			continue
		}
		key := [2]string{event.LogicalPurchaseID, event.EventType}
		identity := dispatchIdentity{event.ProviderObjectRef, p.Account, p.Approval, p.RequestKey, p.Quote, p.Amount}
		if prior, exists := previous[key]; exists && prior.identity != identity {
			finding.Severity, finding.Explanation = "error", "a dispatch retry changed the key or payment binding"
			finding.EventRefs = []int64{prior.seq, event.Seq}
			findings = append(findings, finding)
		} else if !exists {
			previous[key] = priorDispatch{identity, event.Seq}
		}
	}
	return findings
}

// LCY08: Timeout safety — after client timeout, reconcile with provider before another charge.
type LCY08 struct{}

func NewLCY08() *LCY08        { return &LCY08{} }
func (l *LCY08) ID() string   { return "LCY-08" }
func (l *LCY08) Name() string { return "Timeout safety" }
func (l *LCY08) Check(events []trace.Event, ctx CheckContext) []Violation {
	return checkCheckoutRecovery(l, events, true)
}

func checkCheckoutRecovery(inv Invariant, events []trace.Event, timeout bool) []Violation {
	type observation struct {
		key, account, payment    string
		first, claim, unresolved int64
		hasClaim, confirmed      bool
	}
	byPurchase := map[string]observation{}
	var findings []Violation
	add := func(severity, reason string, refs ...int64) {
		findings = append(findings, Violation{InvariantID: inv.ID(), InvariantName: inv.Name(), Severity: severity, Explanation: reason, EventRefs: refs})
	}
	for _, event := range events {
		if event.EventType != trace.EventCheckoutRecovery {
			continue
		}
		var p struct {
			Key     string `json:"key_sha256"`
			Account string `json:"account"`
		}
		if json.Unmarshal(event.PayloadRedacted, &p) != nil || p.Key == "" || p.Account == "" || event.LogicalPurchaseID == "" {
			add("indeterminate", "checkout lacks purchase, account or key evidence", event.Seq)
			continue
		}
		state, exists := byPurchase[event.LogicalPurchaseID]
		if !exists {
			state.key, state.account, state.first = p.Key, p.Account, event.Seq
		} else if state.key != p.Key || state.account != p.Account {
			add("error", "checkout recovery changed its durable key or account", state.first, event.Seq)
			continue
		}
		switch event.Status {
		case "prepared":
		case "possibly_sent":
			if state.hasClaim && (!timeout || !state.confirmed) {
				add("error", "second create claim for the same checkout", state.claim, event.Seq)
			}
			state.claim, state.hasClaim, state.confirmed, state.unresolved = event.Seq, true, false, event.Seq
		case "provider_inconclusive":
			state.unresolved = event.Seq
		case "reconciled", "provider_confirmed":
			if event.ProviderObjectRef == "" {
				add("indeterminate", "provider outcome lacks an object identity", event.Seq)
				break
			}
			if !state.hasClaim {
				add("indeterminate", "original create claim is absent from the retained history", event.Seq)
			}
			if !timeout && state.payment != "" && state.payment != event.ProviderObjectRef {
				add("error", "checkout resolved to distinct provider objects", state.first, event.Seq)
			}
			state.payment, state.confirmed = event.ProviderObjectRef, true
		default:
			add("indeterminate", "checkout history was not observed", event.Seq)
		}
		byPurchase[event.LogicalPurchaseID] = state
	}
	for _, state := range byPurchase {
		if !state.confirmed && (state.hasClaim || state.unresolved != 0) {
			add("indeterminate", "provider outcome remains unresolved", state.unresolved)
		}
	}
	return findings
}

// LCY09: Async compensation — if async payment fails after provisional fulfillment, compensation runs.
type LCY09 struct{}

func NewLCY09() *LCY09        { return &LCY09{} }
func (l *LCY09) ID() string   { return "LCY-09" }
func (l *LCY09) Name() string { return "Async compensation" }
func (l *LCY09) Check(events []trace.Event, ctx CheckContext) []Violation {
	type identity struct{ purchase, key string }
	type observed struct {
		Key         string `json:"effect_key"`
		State       string `json:"job_state"`
		Destination string `json:"destination_disposition"`
		Attempt     int    `json:"attempt"`
		seq         int64
	}
	latest := map[identity]observed{}
	var findings []Violation
	add := func(severity, reason string, seq int64) {
		findings = append(findings, Violation{InvariantID: l.ID(), InvariantName: l.Name(), Severity: severity, Explanation: reason, EventRefs: []int64{seq}})
	}
	for _, event := range events {
		if event.EventType != trace.EventCompensationObservation {
			continue
		}
		var p observed
		if json.Unmarshal(event.PayloadRedacted, &p) != nil || p.Key == "" || event.LogicalPurchaseID == "" {
			add("indeterminate", "compensation lacks effect or purchase identity", event.Seq)
			continue
		}
		p.seq = event.Seq
		key := identity{event.LogicalPurchaseID, p.Key}
		if prior, ok := latest[key]; ok && p.Attempt <= prior.Attempt {
			add("error", "compensation attempt sequence regressed or repeated", event.Seq)
			continue
		}
		latest[key] = p
	}
	for _, p := range latest {
		switch {
		case p.State == "missing_job":
			add("error", "failed or reversed provisional fulfillment has no compensation job", p.seq)
		case p.Attempt == 0:
			add("indeterminate", "no durable destination observation", p.seq)
		case p.Destination == "conflict":
			add("error", "destination evidence conflicts with the compensation identity", p.seq)
		case p.State == "completed" && p.Destination != "applied":
			add("error", "compensation completed without an applied destination observation", p.seq)
		case p.State != "completed" || p.Destination != "applied":
			add("indeterminate", "compensation has not converged at the destination", p.seq)
		}
	}
	return findings
}

// LCY10: Refund consistency — refunded amount never exceeds captured amount.
type LCY10 struct{}

func NewLCY10() *LCY10        { return &LCY10{} }
func (l *LCY10) ID() string   { return "LCY-10" }
func (l *LCY10) Name() string { return "Refund consistency" }
func (l *LCY10) Check(events []trace.Event, ctx CheckContext) []Violation {
	var findings []Violation
	for _, event := range events {
		if event.EventType != trace.EventLedgerSnapshot {
			continue
		}
		var s struct {
			Captured *int64 `json:"captured_minor"`
			Refunded *int64 `json:"refunded_minor"`
			Drained  *bool  `json:"local_drained"`
			Released *int64 `json:"released_reservations"`
			Granted  *int64 `json:"entitlement_units"`
			Reversed *int64 `json:"reversed_entitlement_units"`
		}
		finding := Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq}}
		switch {
		case json.Unmarshal(event.PayloadRedacted, &s) != nil || event.LogicalPurchaseID == "" || s.Captured == nil || s.Refunded == nil:
			finding.Severity, finding.Explanation = "indeterminate", "refund snapshot lacks purchase identity or settlement amounts"
		case *s.Captured < 0 || *s.Refunded < 0 || *s.Refunded > *s.Captured:
			finding.Severity, finding.Explanation = "error", "refunded amount exceeds captured funds or has an invalid sign"
		case *s.Captured == 0 || *s.Refunded < *s.Captured:
			continue
		case s.Drained == nil || !*s.Drained || s.Released == nil || s.Granted == nil || s.Reversed == nil:
			finding.Severity, finding.Explanation = "indeterminate", "full-refund reversal has no completed local stock or entitlement snapshot"
		case *s.Released == 0 && (*s.Granted <= 0 || *s.Reversed != *s.Granted):
			finding.Severity, finding.Explanation = "error", "full refund left inventory and entitlements unreversed"
		default:
			continue
		}
		findings = append(findings, finding)
	}
	return findings
}

// LCY11: Cancellation — canceled payment never fulfills, releases reserved inventory.
type LCY11 struct{}

func NewLCY11() *LCY11        { return &LCY11{} }
func (l *LCY11) ID() string   { return "LCY-11" }
func (l *LCY11) Name() string { return "Cancellation" }
func (l *LCY11) Check(events []trace.Event, ctx CheckContext) []Violation {
	var findings []Violation
	for _, event := range events {
		if event.EventType != trace.EventPaymentState || event.Status != "canceled" {
			continue
		}
		var result struct {
			Effects *struct {
				Authenticated *bool  `json:"authenticated"`
				Held          *int64 `json:"held_reservations"`
				Consumed      *int64 `json:"consumed_reservations"`
				Receipts      *int64 `json:"receipts"`
				Entitlements  *int64 `json:"entitlements"`
				External      *int64 `json:"external_grants"`
			} `json:"cancellation_effects"`
		}
		err := json.Unmarshal(event.PayloadRedacted, &result)
		effects := result.Effects
		finding := Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq}}
		switch {
		case err != nil || effects == nil || effects.Authenticated == nil || !*effects.Authenticated ||
			event.LogicalPurchaseID == "" || event.ProviderObjectRef == "" || effects.Held == nil || effects.Consumed == nil ||
			effects.Receipts == nil || effects.Entitlements == nil || effects.External == nil:
			finding.Severity, finding.Explanation = "indeterminate", "canceled payment lacks authenticated evidence or a local effect snapshot"
		case *effects.Held != 0:
			finding.Severity, finding.Explanation = "error", "canceled payment retained reserved inventory"
		case *effects.Consumed != 0 || *effects.Receipts != 0 || *effects.Entitlements != 0 || *effects.External != 0:
			finding.Severity, finding.Explanation = "error", "canceled payment retained an ordinary fulfillment effect"
		default:
			continue
		}
		findings = append(findings, finding)
	}
	return findings
}

// LCY12: Crash recovery — killing handler at any instrumented point converges with no lost/duplicate effects.
type LCY12 struct{}

func NewLCY12() *LCY12                                                    { return &LCY12{} }
func (l *LCY12) ID() string                                               { return "LCY-12" }
func (l *LCY12) Name() string                                             { return "Crash recovery" }
func (l *LCY12) Check(events []trace.Event, ctx CheckContext) []Violation { return nil }

// LCY13: Acknowledgment discipline — success ack only after durable acceptance.
type LCY13 struct{}

func NewLCY13() *LCY13                                                    { return &LCY13{} }
func (l *LCY13) ID() string                                               { return "LCY-13" }
func (l *LCY13) Name() string                                             { return "Acknowledgment discipline" }
func (l *LCY13) Check(events []trace.Event, ctx CheckContext) []Violation { return nil }

// LCY14: Signature and timestamp — invalid signatures and stale timestamps rejected without side effects.
type LCY14 struct{}

func NewLCY14() *LCY14                                                    { return &LCY14{} }
func (l *LCY14) ID() string                                               { return "LCY-14" }
func (l *LCY14) Name() string                                             { return "Signature and timestamp" }
func (l *LCY14) Check(events []trace.Event, ctx CheckContext) []Violation { return nil }

// LCY15: Manual capture — capture at most authorized capturable amount, never after auth expiry.
type LCY15 struct{}

func NewLCY15() *LCY15        { return &LCY15{} }
func (l *LCY15) ID() string   { return "LCY-15" }
func (l *LCY15) Name() string { return "Manual capture" }
func (l *LCY15) Check(events []trace.Event, ctx CheckContext) []Violation {
	type captureGate struct {
		Authorization *provider.CaptureAuthorization
		RecordedAt    time.Time
		seq           int64
	}
	gates := map[[3]string]captureGate{}
	var findings []Violation
	for _, event := range events {
		if event.EventType != trace.EventPaymentCapture || event.Origin != trace.OriginMerchantObservation {
			continue
		}
		var p struct {
			Phase      string    `json:"phase"`
			Attempt    string    `json:"attempt_id"`
			Currency   string    `json:"currency"`
			Amount     int64     `json:"dispatch_amount_minor"`
			RecordedAt time.Time `json:"observed_at"`
			Transport  struct {
				Authorization *provider.CaptureAuthorization `json:"capture_authorization"`
			} `json:"transport_provenance"`
		}
		if json.Unmarshal(event.PayloadRedacted, &p) != nil {
			continue
		}
		key := [3]string{event.LogicalPurchaseID, event.ProviderObjectRef, p.Attempt}
		if p.Phase == "transport_gate" && p.Attempt != "" {
			gates[key] = captureGate{p.Transport.Authorization, p.RecordedAt, event.Seq}
			continue
		}
		if p.Phase != "request_written" {
			continue
		}
		gate := gates[key]
		auth := gate.Authorization
		finding := Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq}, Severity: "indeterminate"}
		switch {
		case auth == nil || p.Amount <= 0 || p.Currency == "" || event.LogicalPurchaseID == "" || event.ProviderObjectRef == "" ||
			auth.ChargeID == "" || auth.ObservedAt.IsZero() || auth.CaptureBefore.IsZero() || gate.RecordedAt.IsZero() || p.RecordedAt.IsZero():
			finding.Explanation = "written capture lacks a complete authenticated provider authorization"
		case auth.PaymentID != event.ProviderObjectRef || auth.Currency != p.Currency || p.Amount > auth.CapturableMinor ||
			!auth.ObservedAt.Before(auth.CaptureBefore) || !gate.RecordedAt.Before(auth.CaptureBefore):
			finding.Severity, finding.Explanation = "error", "capture exceeds, postdates, or mismatches its authenticated authorization"
			finding.EventRefs = []int64{gate.seq, event.Seq}
		case !p.RecordedAt.Before(auth.CaptureBefore):
			finding.Explanation = "capture write was observed too late to establish transmission before authorization expiry"
			finding.EventRefs = []int64{gate.seq, event.Seq}
		default:
			continue
		}
		findings = append(findings, finding)
	}
	return findings
}

// LCY16: Disputes — dispute event places hold consistent with merchant ledger, blocks fulfillment.
type LCY16 struct{}

func NewLCY16() *LCY16        { return &LCY16{} }
func (l *LCY16) ID() string   { return "LCY-16" }
func (l *LCY16) Name() string { return "Disputes" }
func (l *LCY16) Check(events []trace.Event, ctx CheckContext) []Violation {
	var findings []Violation
	for _, event := range events {
		if event.EventType != trace.EventDisputeHoldSnapshot || (event.Status != "needs_response" && event.Status != "under_review") {
			continue
		}
		var p struct {
			Dispute  string `json:"dispute_id"`
			Charge   string `json:"charge"`
			Account  string `json:"account"`
			Amount   int64  `json:"amount_minor"`
			Captured int64  `json:"captured_minor"`
			Postings *int64 `json:"capture_postings"`
			Active   *int64 `json:"active_local_entitlements"`
			Balances int64  `json:"provider_balance_count"`
			Gross    *int64 `json:"gross_movement_minor"`
			SameCCY  bool   `json:"balance_currency_matches"`
		}
		finding := Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq}, Severity: "indeterminate"}
		switch {
		case json.Unmarshal(event.PayloadRedacted, &p) != nil || event.LogicalPurchaseID == "" || event.ProviderObjectRef == "" ||
			p.Dispute == "" || p.Charge == "" || p.Account == "" || p.Active == nil || p.Postings == nil || p.Amount <= 0 || p.Captured <= 0:
			finding.Explanation = "open dispute lacks local hold and capture bindings"
		case *p.Active != 0 || *p.Postings != 1 || p.Amount > p.Captured:
			finding.Severity, finding.Explanation = "error", "open dispute does not match the local fulfillment hold or capture ledger"
		case p.Balances == 0 || p.Gross == nil || !p.SameCCY:
			finding.Explanation = "open dispute lacks directly comparable provider balance evidence"
		case *p.Gross != -p.Amount:
			finding.Severity, finding.Explanation = "error", "open dispute principal differs from the authenticated gross debit"
		default:
			continue
		}
		findings = append(findings, finding)
	}
	return findings
}

// LCY17: Ledger consistency — order total equals captured minus refunded per order after quiescence.
type LCY17 struct{}

func NewLCY17() *LCY17        { return &LCY17{} }
func (l *LCY17) ID() string   { return "LCY-17" }
func (l *LCY17) Name() string { return "Ledger consistency" }
func (l *LCY17) Check(events []trace.Event, ctx CheckContext) []Violation {
	var findings []Violation
	for _, event := range events {
		if event.EventType != trace.EventLedgerSnapshot {
			continue
		}
		var s struct {
			Drained        *bool  `json:"local_drained"`
			Captured       *int64 `json:"captured_minor"`
			Refunded       *int64 `json:"refunded_minor"`
			LedgerCaptured *int64 `json:"ledger_captured_minor"`
			Net            *int64 `json:"local_net_minor"`
		}
		finding := Violation{InvariantID: l.ID(), InvariantName: l.Name(), EventRefs: []int64{event.Seq}, Severity: "indeterminate"}
		switch {
		case json.Unmarshal(event.PayloadRedacted, &s) != nil || event.LogicalPurchaseID == "" ||
			s.Drained == nil || s.Captured == nil || s.Refunded == nil || s.Net == nil || s.LedgerCaptured == nil:
			finding.Explanation = "ledger snapshot is missing the order identity, totals, or local drain evidence"
		case !*s.Drained:
			finding.Explanation = "local work remains before the ledger can be evaluated at quiescence"
		case *s.Captured < 0 || *s.Refunded < 0 || *s.Refunded > *s.Captured ||
			*s.LedgerCaptured != *s.Captured || *s.Net != *s.Captured-*s.Refunded:
			finding.Severity = "error"
			finding.Explanation = "the drained local ledger differs from captured less refunded"
		default:
			finding.Explanation = "local totals agree but provider quiescence has not been established"
		}
		findings = append(findings, finding)
	}
	return findings
}

// LCY18: Concurrency — two concurrent deliveries of same event do not both apply.
type LCY18 struct{}

func NewLCY18() *LCY18        { return &LCY18{} }
func (l *LCY18) ID() string   { return "LCY-18" }
func (l *LCY18) Name() string { return "Concurrency" }
func (l *LCY18) Check(events []trace.Event, ctx CheckContext) []Violation {
	return nil
}
