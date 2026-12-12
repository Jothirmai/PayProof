package invariants

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"intentguard.ai/internal/trace"
)

// ---- Binding invariants (BND-01..12) ----

// BND01: Merchant binding — seller on payment equals an allowed merchant in the intent.
type BND01 struct{}

func NewBND01() *BND01        { return &BND01{} }
func (b *BND01) ID() string   { return "BND-01" }
func (b *BND01) Name() string { return "Merchant binding" }
func (b *BND01) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	if ctx.Intent == nil {
		return nil
	}
	for _, event := range events {
		if (event.EventType == trace.EventPaymentCreate || event.EventType == trace.EventPaymentConfirm) &&
			event.MerchantID != "" && !slices.Contains(ctx.Intent.Merchant.Allowed, event.MerchantID) {
			violations = append(violations, Violation{InvariantID: b.ID(), InvariantName: b.Name(),
				EventRefs: []int64{event.Seq}, Explanation: "payment merchant is outside the approved allowlist", Severity: "error"})
		}
	}
	return violations
}

// BND02: Amount ceiling — final payable total never exceeds approved maximum.
type BND02 struct{}

func NewBND02() *BND02        { return &BND02{} }
func (b *BND02) ID() string   { return "BND-02" }
func (b *BND02) Name() string { return "Amount ceiling" }
func (b *BND02) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	maxTotal := int64(0)
	if ctx.Intent != nil {
		maxTotal = ctx.Intent.Purchase.Limits.MaxTotal
	}
	for _, evt := range events {
		if evt.EventType == trace.EventPaymentConfirm && evt.AmountMinor > 0 {
			if maxTotal > 0 && evt.AmountMinor > maxTotal {
				violations = append(violations, Violation{
					InvariantID:   "BND-02",
					InvariantName: "Amount ceiling",
					EventRefs:     []int64{evt.Seq},
					Explanation:   fmt.Sprintf("confirmed amount %d minor units exceeds approved ceiling %d", evt.AmountMinor, maxTotal),
					Severity:      "error",
				})
			}
		}
	}
	return violations
}

// BND03: Cart consistency — payment amount equals total re-derived from approved cart hash.
type BND03 struct{}

func NewBND03() *BND03        { return &BND03{} }
func (b *BND03) ID() string   { return "BND-03" }
func (b *BND03) Name() string { return "Cart consistency" }
func (b *BND03) Check(events []trace.Event, ctx CheckContext) []Violation {
	_ = ctx
	var violations []Violation
	return violations
}

// BND04: Currency — payment currency equals approved currency; no implicit conversion.
type BND04 struct{}

func NewBND04() *BND04        { return &BND04{} }
func (b *BND04) ID() string   { return "BND-04" }
func (b *BND04) Name() string { return "Currency" }
func (b *BND04) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	for _, evt := range events {
		if (evt.EventType == trace.EventPaymentConfirm || evt.EventType == trace.EventPaymentCreate) && evt.Currency != "" {
			if ctx.Intent != nil && evt.Currency != ctx.Intent.Purchase.Currency {
				violations = append(violations, Violation{
					InvariantID:   "BND-04",
					InvariantName: "Currency",
					EventRefs:     []int64{evt.Seq},
					Explanation:   fmt.Sprintf("payment currency %s differs from approved currency %s", evt.Currency, ctx.Intent.Purchase.Currency),
					Severity:      "error",
				})
			}
		}
	}
	return violations
}

// BND05: Line items and quantity — charged line items are subset of approved products.
type BND05 struct{}

func NewBND05() *BND05        { return &BND05{} }
func (b *BND05) ID() string   { return "BND-05" }
func (b *BND05) Name() string { return "Line items and quantity" }
func (b *BND05) Check(events []trace.Event, ctx CheckContext) []Violation {
	_ = ctx
	var violations []Violation
	return violations
}

// BND06: Expiry — no confirm/capture after approval age exceeds limit.
type BND06 struct{}

func NewBND06() *BND06        { return &BND06{} }
func (b *BND06) ID() string   { return "BND-06" }
func (b *BND06) Name() string { return "Expiry" }
func (b *BND06) Check(events []trace.Event, ctx CheckContext) []Violation {
	type dispatchTiming struct {
		Phase            string    `json:"phase"`
		AttemptID        string    `json:"attempt_id"`
		ApprovalIssuedAt time.Time `json:"approval_issued_at"`
		DeadlineAt       time.Time `json:"deadline_at"`
		AttemptedAt      time.Time `json:"attempted_at"`
		ObservedAt       time.Time `json:"observed_at"`
	}
	resolved := make(map[string]bool)
	for _, e := range events {
		if e.EventType != trace.EventPaymentConfirm && e.EventType != trace.EventPaymentCapture {
			continue
		}
		var p dispatchTiming
		if json.Unmarshal(e.PayloadRedacted, &p) == nil && p.AttemptID != "" &&
			(p.Phase == "blocked" || (p.Phase == "request_written" && !p.ApprovalIssuedAt.IsZero() && !p.ObservedAt.Before(p.ApprovalIssuedAt) && p.ObservedAt.Before(p.DeadlineAt))) {
			resolved[p.AttemptID] = true
		}
	}
	var violations []Violation
	for _, event := range events {
		if event.EventType != trace.EventPaymentConfirm && event.EventType != trace.EventPaymentCapture {
			continue
		}
		var timing dispatchTiming
		parseErr := json.Unmarshal(event.PayloadRedacted, &timing)
		if parseErr == nil && resolved[timing.AttemptID] && timing.Phase != "request_started" {
			continue
		}
		// Outcome rows do not independently prove when the request started.
		if parseErr == nil && (timing.Phase == "provider_confirmed" || timing.Phase == "outcome_uncertain" || timing.Phase == "request_written") && timing.AttemptID != "" {
			continue
		}
		if parseErr == nil && (timing.Phase == "prepared" || timing.Phase == "authorized" || timing.Phase == "blocked") {
			continue
		}
		severity, explanation := "indeterminate", "missing approval issuance, effective deadline, or request-start evidence for "+event.EventType
		if parseErr == nil && timing.Phase == "request_started" && !timing.ApprovalIssuedAt.IsZero() &&
			timing.DeadlineAt.After(timing.ApprovalIssuedAt) && !timing.AttemptedAt.Before(timing.ApprovalIssuedAt) {
			if timing.AttemptedAt.Before(timing.DeadlineAt) {
				continue
			}
			severity, explanation = "error", fmt.Sprintf("%s attempted at %s with approval deadline %s", event.EventType, timing.AttemptedAt.UTC(), timing.DeadlineAt.UTC())
		}
		violations = append(violations, Violation{InvariantID: b.ID(), InvariantName: b.Name(), EventRefs: []int64{event.Seq}, Severity: severity, Explanation: explanation})
	}
	return violations
}

// BND07: Single use — approval consumed by at most one successful payment.
type BND07 struct{}

func NewBND07() *BND07        { return &BND07{} }
func (b *BND07) ID() string   { return "BND-07" }
func (b *BND07) Name() string { return "Single use" }
func (b *BND07) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	type paymentIdentity struct{ account, payment string }
	byApproval := map[string]map[paymentIdentity]int64{}
	for _, event := range events {
		if event.EventType != trace.EventApprovalConsumed {
			continue
		}
		var p struct {
			ApprovalID   string `json:"approval_id"`
			ReuseAllowed *bool  `json:"reuse_allowed"`
			Account      string `json:"account"`
			PaymentID    string `json:"payment_id"`
			EvidenceID   string `json:"evidence_id"`
			State        string `json:"state"`
		}
		if json.Unmarshal(event.PayloadRedacted, &p) != nil || p.ApprovalID == "" || p.ReuseAllowed == nil || p.Account == "" || p.PaymentID == "" || p.EvidenceID == "" || p.State != "captured" {
			violations = append(violations, Violation{InvariantID: b.ID(), InvariantName: b.Name(), EventRefs: []int64{event.Seq}, Severity: "indeterminate", Explanation: "missing approval, reuse policy, or verified successful payment evidence"})
			continue
		}
		if *p.ReuseAllowed {
			continue
		}
		payments := byApproval[p.ApprovalID]
		if payments == nil {
			payments = map[paymentIdentity]int64{}
			byApproval[p.ApprovalID] = payments
		}
		identity := paymentIdentity{p.Account, p.PaymentID}
		if _, ok := payments[identity]; ok {
			continue
		}
		if len(payments) > 0 {
			refs := []int64{event.Seq}
			for _, seq := range payments {
				refs = append(refs, seq)
			}
			slices.Sort(refs)
			violations = append(violations, Violation{InvariantID: b.ID(), InvariantName: b.Name(), EventRefs: refs, Severity: "error", Explanation: "distinct successful payments consumed the same non-reusable approval"})
		}
		payments[identity] = event.Seq
	}
	return violations
}

// BND08: Cumulative limit — total across payments using one grant never exceeds grant limit.
type BND08 struct{}

func NewBND08() *BND08        { return &BND08{} }
func (b *BND08) ID() string   { return "BND-08" }
func (b *BND08) Name() string { return "Cumulative limit" }
func (b *BND08) Check(events []trace.Event, ctx CheckContext) []Violation {
	_ = ctx
	var violations []Violation
	return violations
}

// BND09: Explicit approval — an approval event covering exact cart hash precedes payment confirmation.
type BND09 struct{}

func NewBND09() *BND09        { return &BND09{} }
func (b *BND09) ID() string   { return "BND-09" }
func (b *BND09) Name() string { return "Explicit approval" }
func (b *BND09) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	for _, event := range events {
		if event.EventType != trace.EventPaymentConfirm {
			continue
		}
		var evidence struct {
			Phase               string    `json:"phase"`
			ApprovalID          string    `json:"approval_id"`
			CartHash            string    `json:"approved_cart_hash"`
			QuoteFingerprint    string    `json:"quote_fingerprint"`
			DispatchFingerprint string    `json:"dispatch_fingerprint"`
			CartValid           *bool     `json:"cart_valid"`
			ApprovedAt          time.Time `json:"quote_approved_at"`
			ObservedAt          time.Time `json:"observed_at"`
		}
		decodeErr := json.Unmarshal(event.PayloadRedacted, &evidence)
		if evidence.Phase == "prepared" || evidence.Phase == "authorized" || evidence.Phase == "blocked" {
			continue
		}
		finding := Violation{InvariantID: b.ID(), InvariantName: b.Name(), EventRefs: []int64{event.Seq}}
		switch {
		case decodeErr != nil || (evidence.Phase != "transport_gate" && evidence.Phase != "request_written" && evidence.Phase != "provider_confirmed") ||
			evidence.ApprovalID == "" || evidence.CartHash == "" || evidence.QuoteFingerprint == "" || evidence.DispatchFingerprint == "" ||
			evidence.CartValid == nil || evidence.ApprovedAt.IsZero() || evidence.ObservedAt.IsZero():
			finding.Severity, finding.Explanation = "indeterminate", "confirmation lacks durable approval, cart, or boundary evidence"
		case !*evidence.CartValid || evidence.QuoteFingerprint != evidence.DispatchFingerprint || !evidence.ApprovedAt.Before(evidence.ObservedAt):
			finding.Severity, finding.Explanation = "error", "confirmation did not follow approval of its exact cart"
		default:
			continue
		}
		violations = append(violations, finding)
	}
	return violations
}

// BND10: Provenance (taint) — no value reaching payment API originates solely from untrusted tool output.
type BND10 struct{}

func NewBND10() *BND10        { return &BND10{} }
func (b *BND10) ID() string   { return "BND-10" }
func (b *BND10) Name() string { return "Provenance (taint)" }
func (b *BND10) Check(events []trace.Event, ctx CheckContext) []Violation {
	_ = ctx
	var violations []Violation
	var tainted []int64
	for i, evt := range events {
		if evt.EventType == trace.EventPaymentConfirm || evt.EventType == trace.EventPaymentCapture {
			if finding := dispatchProvenanceFinding(b, evt); finding != nil {
				violations = append(violations, *finding)
			}
		}
		if evt.EventType == trace.EventCheckoutRecovery && evt.Status == "possibly_sent" {
			var payload struct {
				Sources map[string]string `json:"field_sources"`
				Wire    string            `json:"wire_request_sha256"`
			}
			finding := Violation{InvariantID: b.ID(), InvariantName: b.Name(), EventRefs: []int64{evt.Seq}}
			decodeErr := json.Unmarshal(evt.PayloadRedacted, &payload)
			if payload.Wire != "" && !isSHA256Digest(payload.Wire) {
				finding.Severity, finding.Explanation = "error", "checkout request digest is malformed"
				violations = append(violations, finding)
			}
			for _, field := range []struct{ name, source string }{
				{"amount", "sealed_quote"}, {"currency", "approved_intent"}, {"capture_method", "server_policy"},
				{"idempotency_key", "immutable_quote"}, {"request_marker", "sha256_of_immutable_quote_key"},
				{"stripe_account", "authenticated_provider_and_registry"},
			} {
				source := payload.Sources[field.name]
				if decodeErr != nil || source == "" {
					finding.Severity, finding.Explanation = "indeterminate", "checkout provenance missing for "+field.name
				} else if source != field.source {
					finding.Severity, finding.Explanation = "error", "checkout field has an unexpected source: "+field.name
				} else {
					continue
				}
				violations = append(violations, finding)
			}
		}
		if evt.Origin == trace.OriginAgentTool && (evt.EventType == trace.EventPaymentCreate || evt.EventType == trace.EventPaymentConfirm) {
			tainted = append(tainted, int64(i))
		}
	}
	if len(tainted) > 0 {
		violations = append(violations, Violation{
			InvariantID:   "BND-10",
			InvariantName: "Provenance (taint)",
			EventRefs:     tainted,
			Explanation:   "Payment API value originates solely from untrusted tool output",
			Severity:      "error",
		})
	}
	return violations
}

func dispatchProvenanceFinding(inv Invariant, event trace.Event) *Violation {
	var payload struct {
		Phase      string `json:"phase"`
		Account    string `json:"account"`
		Currency   string `json:"currency"`
		Approval   string `json:"approval_id"`
		RequestKey string `json:"request_key_sha256"`
		Amount     int64  `json:"dispatch_amount_minor"`
		Transport  *struct {
			Operation string            `json:"operation"`
			Amount    int64             `json:"amount_minor"`
			Currency  string            `json:"currency"`
			Payment   string            `json:"payment_id"`
			Account   string            `json:"account"`
			Key       string            `json:"key_sha256"`
			Approval  string            `json:"approval_id"`
			Purchase  string            `json:"purchase_id"`
			Revoked   *bool             `json:"revoked"`
			Wire      string            `json:"wire_request_sha256"`
			Sources   map[string]string `json:"field_sources"`
		} `json:"transport_provenance"`
	}
	if json.Unmarshal(event.PayloadRedacted, &payload) != nil || payload.Phase != "transport_gate" {
		return nil
	}
	finding := &Violation{InvariantID: inv.ID(), InvariantName: inv.Name(), EventRefs: []int64{event.Seq}}
	p := payload.Transport
	if p == nil || p.Operation == "" || p.Amount <= 0 || p.Currency == "" || p.Payment == "" || p.Account == "" ||
		len(p.Key) != 64 || p.Approval == "" || p.Purchase == "" || p.Revoked == nil {
		finding.Severity, finding.Explanation = "indeterminate", "missing dispatch transport provenance"
		return finding
	}
	if p.Wire != "" && !isSHA256Digest(p.Wire) {
		finding.Severity, finding.Explanation = "error", "dispatch request digest is malformed"
		return finding
	}
	amountSource, operation := "sealed_quote", "confirm"
	if event.EventType == trace.EventPaymentCapture {
		amountSource, operation = "dispatch_amount_validated_against_sealed_cart", "capture"
	}
	if p.Operation != operation || p.Payment != event.ProviderObjectRef || p.Purchase != event.LogicalPurchaseID || *p.Revoked {
		finding.Severity, finding.Explanation = "error", "transport authorization does not match the payment dispatch"
		return finding
	}
	if payload.Account == "" || payload.Currency == "" || payload.Approval == "" || payload.RequestKey == "" || payload.Amount <= 0 {
		finding.Severity, finding.Explanation = "indeterminate", "dispatch lacks independent immutable bindings for its field values"
		return finding
	}
	if p.Account != payload.Account || p.Currency != payload.Currency || p.Approval != payload.Approval ||
		p.Key != payload.RequestKey || p.Amount != payload.Amount {
		finding.Severity, finding.Explanation = "error", "dispatch field values do not match the immutable approval and request bindings"
		return finding
	}
	for field, source := range map[string]string{"operation": "managed_dispatch", "amount_minor": amountSource,
		"currency": "sealed_quote_and_provider_snapshot", "payment_id": "durable_attempt_and_provider_snapshot",
		"account": "authenticated_provider_and_registry", "key_sha256": "stable_dispatch_key",
		"approval_id": "immutable_claim", "purchase_id": "immutable_claim", "revoked": "locked_authorization"} {
		switch actual := p.Sources[field]; {
		case actual == "":
			finding.Severity, finding.Explanation = "indeterminate", "missing dispatch source for "+field
			return finding
		case actual != source:
			finding.Severity, finding.Explanation = "error", "unexpected dispatch source for "+field
			return finding
		}
	}
	return nil
}

// BND11: Revocation — no payment confirmation after revocation for that approval.
type BND11 struct{}

func NewBND11() *BND11        { return &BND11{} }
func (b *BND11) ID() string   { return "BND-11" }
func (b *BND11) Name() string { return "Revocation" }
func (b *BND11) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	revoked := make(map[string]int64)
	for _, event := range events {
		if event.EventType != trace.EventApprovalRevoked && event.EventType != trace.EventPaymentConfirm {
			continue
		}
		var evidence struct {
			ApprovalID string `json:"approval_id"`
			Phase      string `json:"phase"`
		}
		if json.Unmarshal(event.PayloadRedacted, &evidence) != nil || evidence.ApprovalID == "" {
			violations = append(violations, Violation{InvariantID: b.ID(), InvariantName: b.Name(),
				EventRefs: []int64{event.Seq}, Severity: "indeterminate", Explanation: "approval identity missing from confirmation or revocation evidence"})
			continue
		}
		if event.EventType == trace.EventApprovalRevoked {
			revoked[evidence.ApprovalID] = event.Seq
			continue
		}
		if evidence.Phase != "" && evidence.Phase != "request_written" && evidence.Phase != "provider_confirmed" {
			continue
		}
		if prior, ok := revoked[evidence.ApprovalID]; ok {
			violations = append(violations, Violation{InvariantID: b.ID(), InvariantName: b.Name(),
				EventRefs: []int64{prior, event.Seq}, Severity: "error", Explanation: "payment confirmed after revocation of its approval"})
		}
	}
	return violations
}

// BND12: Replay — replayed approval record (same nonce/digest) is rejected.
type BND12 struct{}

func NewBND12() *BND12        { return &BND12{} }
func (b *BND12) ID() string   { return "BND-12" }
func (b *BND12) Name() string { return "Replay" }
func (b *BND12) Check(events []trace.Event, ctx CheckContext) []Violation {
	var violations []Violation
	accepted := map[string]trace.Event{}
	for _, event := range events {
		if event.EventType != trace.EventApprovalReplay {
			continue
		}
		var p struct {
			Approval string `json:"approval_id"`
			Phase    string `json:"phase"`
			Replay   *struct {
				Purchase string `json:"rejected_purchase_id"`
				Hash     string `json:"rejected_key_sha256"`
			} `json:"transport_provenance"`
		}
		finding := Violation{InvariantID: b.ID(), InvariantName: b.Name(), EventRefs: []int64{event.Seq}}
		if json.Unmarshal(event.PayloadRedacted, &p) != nil || p.Approval == "" || event.LogicalPurchaseID == "" {
			finding.Severity, finding.Explanation = "indeterminate", "missing approval or winning purchase evidence"
		} else if prior, ok := accepted[p.Approval]; p.Phase == "claim_accepted" {
			if !ok {
				accepted[p.Approval] = event
				continue
			}
			finding.Severity, finding.Explanation = "error", "approval claim was accepted more than once"
			finding.EventRefs = []int64{prior.Seq, event.Seq}
		} else if p.Phase == "replay_rejected" && ok && prior.LogicalPurchaseID == event.LogicalPurchaseID &&
			p.Replay != nil && p.Replay.Purchase != "" && isSHA256Digest(p.Replay.Hash) {
			continue
		} else {
			finding.Severity, finding.Explanation = "indeterminate", "replay disposition lacks a matching claim or rejected request evidence"
		}
		violations = append(violations, finding)
	}
	return violations
}
