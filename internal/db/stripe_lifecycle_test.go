package db

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/scheduler"
	"intentguard.ai/internal/trace"
)

// signLifecycleFixture exercises the real snapshot verifier with a local key.
func signLifecycleFixture(t *testing.T, raw []byte) provider.ProviderEvent {
	t.Helper()
	const secret = "whsec_local_lifecycle_fixture"
	verifier, err := stripe.NewWebhookVerifier(secret, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.", now)
	mac.Write(raw)
	event, err := verifier.VerifyAndDecodeWebhook(raw, fmt.Sprintf("t=%d,v1=%x", now, mac.Sum(nil)))
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func TestManagedOrderIndependencePostgres(t *testing.T) {
	if os.Getenv("INTENTGUARD_QUEUE_TEST") != "1" {
		t.Skip("requires an isolated PostgreSQL test database")
	}
	const fixture = "managed-capture-refund-stale-decline"
	const window = 5 * time.Second
	recorder := trace.NewRecorder(fixture, false)
	var snapshots []trace.Event
	scenario := scheduler.Scenario{
		Steps: []scheduler.Step{
			{ID: "capture", Kind: scheduler.StepKindDeliver},
			{ID: "refund", Kind: scheduler.StepKindDeliver},
			{ID: "stale-decline", Kind: scheduler.StepKindDeliver},
		},
		Execute: func(steps []scheduler.Step) (scheduler.Trace, error) {
			order := []string{steps[0].ID, steps[1].ID, steps[2].ID}
			name := strings.Join(order, ",")
			var digest string
			ok := t.Run(name, func(t *testing.T) {
				d, ctx := managedQuoteIntegrationDB(t)
				const merchant, account, item = "order-fixture", "acct_OrderFixture", "unit"
				if err := d.ProvisionMerchant(ctx, merchant, account); err != nil {
					t.Fatal(err)
				}
				if err := d.SetInitialInventory(ctx, merchant, item, 1); err != nil {
					t.Fatal(err)
				}
				intent, purchase := uuid.NewString(), uuid.NewString()
				for _, row := range []struct {
					query string
					args  []any
				}{
					{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
					  VALUES (?,'schedule',?,'usd',1500,?,'APPROVED',clock_timestamp()+interval '1 hour')`, []any{intent, merchant, []byte(fixture)}},
					{"INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'schedule','pending')", []any{purchase, intent}},
					{"INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,?,1)", []any{intent, item}},
				} {
					if err := d.Exec(row.query, row.args...).Error; err != nil {
						t.Fatal(err)
					}
				}
				input := QuoteApproval{PurchaseID: purchase, ItemID: item, Quantity: 1, UnitPriceMinor: 1500,
					RequestKey: strings.ReplaceAll(uuid.NewString(), "-", ""), ExpiresAt: time.Now().Add(15 * time.Minute)}
				if _, err := d.ApproveQuote(ctx, input); err != nil {
					t.Fatal(err)
				}
				api := &dispatchFixture{accountFixture: accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_order_fixture"), account: account},
					status: "requires_payment_method"}
				payment, err := d.RequestApprovedPayment(ctx, api, purchase)
				if err != nil {
					t.Fatal(err)
				}
				activeFixtureClock := func(w dispatchExpiryWindow) time.Time {
					// This fixture tests delivery order. Expiry and a backward database clock have separate boundary tests.
					return w.IssuedAt.Add(time.Second)
				}
				if _, err := d.dispatchApprovedPayment(ctx, api, purchase, "confirm", 0, activeFixtureClock, nil); err != nil {
					t.Fatal(err)
				}
				if _, err := d.dispatchApprovedPayment(ctx, api, purchase, "capture", 1500, activeFixtureClock, nil); !errors.Is(err, ErrPaymentOutcomeUnknown) || api.captures != 1 {
					t.Fatalf("fixture did not commit one capture: %v", err)
				}
				eventInputs := map[string]provider.ProviderEvent{
					"capture":       {Type: "payment_intent.succeeded", PaymentStatus: "succeeded", AmountReceivedMinor: 1500},
					"refund":        {Type: "refund.created", PaymentStatus: "succeeded", ProviderID: "re_lcy05_fixture"},
					"stale-decline": {Type: "payment_intent.payment_failed", PaymentStatus: "requires_payment_method"},
				}
				canonicalInputs, err := json.Marshal(eventInputs)
				if err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				drain := func() {
					t.Helper()
					for time.Since(started) < window {
						processed, err := d.ProcessStripeInbox(ctx)
						if err != nil {
							t.Fatal(err)
						}
						if !processed {
							return
						}
					}
					t.Fatal("closed fixture did not drain inside the window")
				}
				for _, kind := range order {
					event := eventInputs[kind]
					object, objectKind := payment.ProviderID, "payment_intent"
					if kind == "refund" {
						object, objectKind = event.ProviderID, "refund"
					}
					raw := []byte(fmt.Sprintf(`{"id":%q,"object":"event","account":%q,"type":%q,"created":%d,"livemode":false,"data":{"object":{"id":%q,"object":%q,"payment_intent":%q,"charge":"ch_lcy05_fixture","latest_charge":"ch_lcy05_fixture","amount":1500,"amount_received":%d,"status":%q,"currency":"usd"}}}`,
						"evt_lcy05_"+strings.ReplaceAll(kind, "-", "_"), account, event.Type, started.Unix(), object, objectKind, payment.ProviderID, event.AmountReceivedMinor, event.PaymentStatus))
					if err := d.AcceptStripeEvent(ctx, signLifecycleFixture(t, raw)); err != nil {
						t.Fatal(err)
					}
					drain()
				}
				q, err := d.ObservePurchaseQuiescence(ctx, purchase)
				if err != nil || !q.Satisfied() || q.State != "refunded" || q.Receipts != 1 || q.CapturedMinor != 1500 || q.RefundedMinor != 1500 {
					t.Fatalf("unexpected merchant state: %+v %v", q, err)
				}
				var effects struct {
					Available, Reversed  int64
					Reservation, Attempt string
				}
				if err := d.Raw(`SELECT s.available,r.status AS reservation,a.state AS attempt,
					l.reversed_quantity AS reversed FROM inventory_reservations r JOIN approved_quotes q USING(purchase_id)
					JOIN sandbox_inventory s ON s.merchant_id=q.merchant_id AND s.item_id=q.item_id
					JOIN payment_attempts a USING(purchase_id) JOIN local_entitlements l ON l.purchase_id=r.purchase_id
					WHERE r.purchase_id=?`, purchase).Scan(&effects).Error; err != nil ||
					effects.Reservation != "consumed" || effects.Attempt != "succeeded" || effects.Available != 0 || effects.Reversed != 1 {
					t.Fatalf("unexpected durable effects: %+v %v", effects, err)
				}
				state, err := json.Marshal([]any{q, effects})
				if err != nil {
					t.Fatal(err)
				}
				digest = fmt.Sprintf("%x", sha256.Sum256(state))
				payload, err := json.Marshal(map[string]any{
					"delivery_order": name, "input_sha256": fmt.Sprintf("%x", sha256.Sum256(canonicalInputs)), "state_sha256": digest,
					"window_ms": window.Milliseconds(), "elapsed_ms": time.Since(started).Milliseconds(), "closed_fixture_drained": true,
				})
				if err != nil {
					t.Fatal(err)
				}
				eventHash := sha256.Sum256(payload)
				event, err := recorder.Record(trace.Event{EventType: trace.EventOrderReplaySnapshot, Origin: trace.OriginMerchantObservation,
					LogicalPurchaseID: fixture, PayloadRedacted: payload, PayloadDigest: eventHash[:]})
				if err != nil {
					t.Fatal(err)
				}
				snapshots = append(snapshots, event)
				t.Logf("delivery order %s: %s", name, payload)
			})
			if !ok {
				return scheduler.Trace{}, fmt.Errorf("delivery order %s failed", name)
			}
			return scheduler.Trace{StateDigest: digest}, nil
		},
	}
	runs, err := scheduler.NewScheduler(6, 0, 42).Explore(scenario)
	if err != nil || len(runs) != 6 {
		t.Fatalf("expected six delivery schedules: count=%d err=%v", len(runs), err)
	}
	if err := trace.VerifyChain(snapshots); err != nil {
		t.Fatal(err)
	}
	if findings := invariants.NewLCY05().Check(snapshots, invariants.CheckContext{}); len(findings) != 0 {
		t.Fatalf("closed PostgreSQL fixture did not converge: %+v", findings)
	}
	if len(snapshots) != 6 {
		t.Fatalf("expected six retained snapshots, got %d", len(snapshots))
	}
	retained, err := json.Marshal(snapshots)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("LCY-05 local trace: %s", retained)
	var payload map[string]any
	if err := json.Unmarshal(snapshots[5].PayloadRedacted, &payload); err != nil {
		t.Fatal(err)
	}
	payload["state_sha256"] = fmt.Sprintf("%x", sha256.Sum256([]byte("lost durable refund effect")))
	snapshots[5].PayloadRedacted, err = json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if findings := invariants.NewLCY05().Check(snapshots, invariants.CheckContext{}); len(findings) != 1 || findings[0].Severity != "error" {
		t.Fatalf("different final state was not flagged: %+v", findings)
	}
}

func TestStripeLifecycleAndCommitBoundariesPostgres(t *testing.T) {
	const seed = 42
	scenario := scheduler.Scenario{
		Steps: []scheduler.Step{
			{ID: "late-failure", Kind: scheduler.StepKindDeliver},
			{ID: "stale-refund", Kind: scheduler.StepKindDeliver},
		},
		Execute: func(steps []scheduler.Step) (scheduler.Trace, error) {
			schedule, err := json.Marshal(steps)
			if err != nil {
				return scheduler.Trace{}, err
			}
			name := fmt.Sprintf("seed_%d_%s_first", seed, steps[0].ID)
			ok := t.Run(name, func(t *testing.T) {
				t.Logf("seed=%d schedule=%s", seed, schedule)
				verifyStripeLifecycle(t, steps[0].ID == "stale-refund")
			})
			if !ok {
				return scheduler.Trace{}, fmt.Errorf("PostgreSQL lifecycle scenario failed: %s", name)
			}
			return scheduler.Trace{}, nil
		},
	}
	runs, err := scheduler.NewScheduler(2, 0, seed).Explore(scenario)
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs=%d err=%v", len(runs), err)
	}
}

func verifyStripeLifecycle(t *testing.T, refundFirst bool) {
	d, ctx := integrationDB(t, "0001_core.sql", "0004_stripe_inbox_processing.sql", "0005_stripe_lifecycle.sql", "0007_inbox_diagnostics.sql", "0008_stripe_account_binding.sql", "0006_payment_requests.sql", "0009_trusted_quotes.sql", "0010_authorized_payment_effects.sql", "0011_replay_compensation_disputes.sql", "0012_capture_allocation.sql", "0013_provider_reconciliation.sql", "0014_quote_cart_lines.sql", "0015_stripe_delivery_conflicts.sql", "0017_external_fulfillment.sql", "0018_external_fulfillment_observations.sql", "0019_external_fulfillment_recovery.sql", "0020_stripe_duplicate_delivery_count.sql", "0021_reusable_grants.sql", "0022_stripe_capture_recoveries.sql", "0024_approved_payable_components.sql", "0025_approved_cart_seals.sql", "0026_intent_product_limits.sql", "0027_stripe_refund_balance_evidence.sql", "0028_approval_dispatch_expiry.sql", "0029_single_use_capture_consumption.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0032_stripe_lifecycle_evidence.sql", "0033_managed_authorization_evidence.sql", "0034_stripe_transition_causality.sql", "0035_dispatch_transport_provenance.sql", "0036_inventory_cancellation_observation.sql", "0037_compensation_observations.sql", "0038_provisional_grant_authorizations.sql", "0039_fulfillment_authorizations.sql", "0040_checkout_wire_provenance.sql", "0041_stripe_lifecycle_transition_guards.sql", "0042_provider_quiescence_evidence.sql", "0043_guarded_checkout_recovery.sql", "0044_provisional_failure_observations.sql", "0046_stripe_snapshot_redelivery.sql")
	intentID, purchaseID, attemptID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	paymentID := "pi_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	inserts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO intents(id, agent_id, merchant_id, currency, max_total_minor, cart_digest, status, expires_at)
        VALUES (?, 'session', 'merchant', 'usd', 2500, ?, 'APPROVED', now() + interval '1 hour')`, []any{intentID, []byte("fixture")}},
		{"INSERT INTO purchases(id, intent_id, merchant_order_ref, state) VALUES (?, ?, 'test', 'pending')", []any{purchaseID, intentID}},
		{`INSERT INTO payment_attempts(id, purchase_id, provider, provider_payment_id, idempotency_key, amount_minor, currency, state)
        VALUES (?, ?, 'stripe', ?, ?, 2500, 'usd', 'pending')`, []any{attemptID, purchaseID, paymentID, attemptID}},
	}
	defer func() {
		for _, cleanup := range []struct{ sql, arg string }{
			{"DELETE FROM inbox WHERE provider_event_id IN (SELECT id FROM provider_events WHERE provider_payment_id = ?)", paymentID},
			{"DELETE FROM provider_events WHERE provider_payment_id = ?", paymentID},
			{"DELETE FROM stripe_refunds WHERE payment_attempt_id = ?", attemptID},
			{"DELETE FROM business_effects WHERE purchase_id = ?", purchaseID},
			{"DELETE FROM payment_attempts WHERE id = ?", attemptID},
			{"DELETE FROM purchases WHERE id = ?", purchaseID},
			{"DELETE FROM intents WHERE id = ?", intentID},
		} {
			if err := d.Exec(cleanup.sql, cleanup.arg).Error; err != nil {
				t.Error(err)
			}
		}
	}()
	for _, insert := range inserts {
		if err := d.Exec(insert.sql, insert.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	const secret = "whsec_local_lifecycle_fixture"
	verifier, err := stripe.NewWebhookVerifier(secret, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	account := ""
	enqueue := func(kind, status, object, currency string, amount int64) string {
		t.Helper()
		id := "evt_" + uuid.NewString()
		now := time.Now().Unix()
		objectKind := "refund"
		if object == paymentID {
			objectKind = "payment_intent"
		} else {
			object = strings.ReplaceAll(object, "-", "")
		}
		received := int64(0)
		if kind == "payment_intent.succeeded" {
			received = amount
		}
		raw := []byte(fmt.Sprintf(`{"id":%q,"object":"event","account":%q,"type":%q,"created":%d,"livemode":false,"data":{"object":{"id":%q,"object":%q,"payment_intent":%q,"charge":"ch_lifecycle_fixture","latest_charge":"ch_lifecycle_fixture","status":%q,"amount":%d,"amount_received":%d,"currency":%q}}}`, id, account, kind, now, object, objectKind, paymentID, status, amount, received, currency))
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "%d.", now)
		mac.Write(raw)
		verified, err := verifier.VerifyAndDecodeWebhook(raw, fmt.Sprintf("t=%d,v1=%x", now, mac.Sum(nil)))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.AcceptStripeEvent(ctx, verified); err != nil {
			t.Fatal(err)
		}
		return id
	}
	check := func(eventID, inbox, state string, refunded, receipts int64) {
		t.Helper()
		var got struct {
			Inbox, State       string
			Refunded, Receipts int64
		}
		err := d.Raw(`
            SELECT i.processing_state AS inbox, p.state, a.refunded_minor AS refunded,
                (SELECT count(*) FROM business_effects WHERE purchase_id = p.id) AS receipts
            FROM payment_attempts a JOIN purchases p ON p.id = a.purchase_id
            JOIN provider_events e ON e.provider_payment_id = a.provider_payment_id
            JOIN inbox i ON i.provider_event_id = e.id WHERE e.provider_event_id = ?
        `, eventID).Scan(&got).Error
		t.Logf("transition inbox=%s purchase=%s refunded=%d receipts=%d", got.Inbox, got.State, got.Refunded, got.Receipts)
		if err != nil || got.Inbox != inbox || got.State != state || got.Refunded != refunded || got.Receipts != receipts {
			t.Fatalf("event %s: got %+v, want %s/%s/%d/%d: %v", eventID, got, inbox, state, refunded, receipts, err)
		}
	}
	process := func() {
		t.Helper()
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("processed=%v err=%v", ok, err)
		}
	}
	if err := d.Exec("UPDATE intents SET stripe_account_id='acct_correct' WHERE id=?", intentID).Error; err != nil {
		t.Fatal(err)
	}
	for _, supplied := range []string{"", "acct_wrong"} {
		account = supplied
		event := enqueue("payment_intent.succeeded", "succeeded", paymentID, "usd", 2500)
		process()
		check(event, "needs_review", "pending", 0, 0)
	}
	account = "acct_correct"
	cancel := enqueue("payment_intent.canceled", "canceled", paymentID, "usd", 2500)
	process()
	check(cancel, "processed", "canceled", 0, 0)
	late := enqueue("payment_intent.succeeded", "succeeded", paymentID, "usd", 2500)
	process()
	check(late, "needs_review", "canceled", 0, 0)
	// Reset the test fixture for the independent successful lifecycle.
	if err := d.Exec("UPDATE purchases SET state='pending' WHERE id=?", purchaseID).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("UPDATE payment_attempts SET state='pending' WHERE id=?", attemptID).Error; err != nil {
		t.Fatal(err)
	}
	dup := d.Exec(`INSERT INTO payment_attempts (id,purchase_id,provider,provider_payment_id,idempotency_key,amount_minor,currency,state)
        VALUES (?,?,'stripe',?,?,2500,'usd','pending')`, uuid.NewString(), purchaseID, paymentID, uuid.NewString())
	if dup.Error == nil {
		t.Fatal("a second attempt could bind the same Stripe payment")
	}
	legacy := enqueue("payment_intent.payment_failed", "requires_payment_method", paymentID, "usd", 0)
	process()
	check(legacy, "needs_review", "pending", 0, 0)
	var reason string
	if err := d.Raw(`SELECT i.processing_reason FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
        WHERE e.provider_event_id=?`, legacy).Scan(&reason).Error; err != nil || reason != "payment_amount_missing_or_mismatch" {
		t.Fatalf("legacy event reason=%q error=%v", reason, err)
	}
	for _, tc := range []struct {
		ceiling  int64
		currency string
	}{{2499, "usd"}, {2500, "eur"}} {
		if err := d.Exec("UPDATE intents SET max_total_minor = ?, currency = ? WHERE id = ?", tc.ceiling, tc.currency, intentID).Error; err != nil {
			t.Fatal(err)
		}
		event := enqueue("payment_intent.succeeded", "succeeded", paymentID, "usd", 2500)
		process()
		check(event, "needs_review", "pending", 0, 0)
		if err := d.Raw(`SELECT i.processing_reason FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
            WHERE e.provider_event_id=?`, event).Scan(&reason).Error; err != nil || reason != "payment_intent_binding_mismatch" {
			t.Fatalf("binding mismatch reason=%q error=%v", reason, err)
		}
	}
	if err := d.Exec("UPDATE intents SET max_total_minor = 2500, currency = 'usd' WHERE id = ?", intentID).Error; err != nil {
		t.Fatal(err)
	}
	fail := enqueue("payment_intent.payment_failed", "requires_payment_method", paymentID, "usd", 2500)
	process()
	check(fail, "processed", "payment_failed", 0, 0)
	refundID := "re_" + uuid.NewString()
	early := enqueue("refund.created", "succeeded", refundID, "usd", 1000)
	process()
	check(early, "awaiting_capture", "payment_failed", 0, 0)
	success := enqueue("payment_intent.succeeded", "succeeded", paymentID, "usd", 2500)
	interrupted := errors.New("simulated restart")
	for _, boundary := range []string{"before_commit", "after_commit"} {
		_, err := d.processStripeInbox(ctx, func(reached string) error {
			if reached == boundary {
				t.Logf("interrupt boundary=%s", reached)
				return interrupted
			}
			return nil
		})
		if !errors.Is(err, interrupted) {
			t.Fatalf("%s was not reached: %v", boundary, err)
		}
		if boundary == "before_commit" {
			check(success, "queued", "payment_failed", 0, 0)
		}
	}
	check(success, "processed", "succeeded", 0, 1)
	process()
	check(early, "processed", "partially_refunded", 1000, 1)
	cases := []struct {
		kind, status, object, currency, inbox, state string
		amount, refunded                             int64
	}{
		{"payment_intent.payment_failed", "requires_payment_method", paymentID, "usd", "processed", "partially_refunded", 2500, 1000},
		{"refund.updated", "pending", refundID, "usd", "processed", "partially_refunded", 1000, 1000},
		{"refund.failed", "failed", refundID, "usd", "needs_review", "partially_refunded", 1000, 1000},
		{"refund.failed", "succeeded", "re_" + uuid.NewString(), "usd", "needs_review", "partially_refunded", 1500, 1000},
		{"refund.updated", "succeeded", refundID, "usd", "needs_review", "partially_refunded", 500, 1000},
		{"refund.updated", "succeeded", "re_" + uuid.NewString(), "eur", "needs_review", "partially_refunded", 500, 1000},
		{"refund.updated", "succeeded", "re_" + uuid.NewString(), "usd", "needs_review", "partially_refunded", 1501, 1000},
		{"refund.updated", "succeeded", "re_" + uuid.NewString(), "usd", "processed", "refunded", 1500, 2500},
		{"payment_intent.succeeded", "succeeded", paymentID, "usd", "processed", "refunded", 2500, 2500},
	}
	if refundFirst {
		cases[0], cases[1] = cases[1], cases[0]
	}
	for _, tc := range cases {
		event := enqueue(tc.kind, tc.status, tc.object, tc.currency, tc.amount)
		process()
		check(event, tc.inbox, tc.state, tc.refunded, 1)
	}
}
