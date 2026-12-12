package stripeintegration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

func TestSandboxConfirmedPaymentWebhook(t *testing.T) {
	if os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SMOKE") != "1" {
		t.Skip("requires Stripe sandbox, forwarding listener, merchant and worker")
	}
	if os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Fatal("explicit INTENTGUARD_DB_DSN required")
	}
	sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal("could not load database configuration")
	}
	cfg.LogLevel = "silent"
	database, err := db.New(cfg)
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	defer database.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	id := uuid.NewString()
	created, err := sandbox.CreatePayment(ctx, provider.CreatePaymentRequest{
		AmountMinor: 2500, Currency: "usd", IdempotencyKey: id + "-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	intentID, purchaseID := uuid.NewString(), uuid.NewString()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO intents (id, agent_id, merchant_id, currency, max_total_minor, cart_digest, status, expires_at)
          VALUES (?, 'stripe-smoke', 'local-merchant', 'usd', 2500, ?, 'APPROVED', now() + interval '1 hour')`, []any{intentID, []byte(id)}},
		{`INSERT INTO purchases (id, intent_id, merchant_order_ref, state)
          VALUES (?, ?, ?, 'pending')`, []any{purchaseID, intentID, id}},
		{`INSERT INTO payment_attempts (id, purchase_id, provider, provider_payment_id, idempotency_key, amount_minor, currency, state)
          VALUES (?, ?, 'stripe', ?, ?, 2500, 'usd', 'pending')`, []any{id, purchaseID, created.ProviderID, id + "-create"}},
	} {
		if err := database.WithContext(ctx).Exec(statement.sql, statement.args...).Error; err != nil {
			t.Fatal("could not seed test purchase and payment attempt")
		}
	}
	t.Logf("sandbox payment %s, local purchase %s", created.ProviderID, purchaseID)
	lifecycle := os.Getenv("INTENTGUARD_STRIPE_LIFECYCLE_SMOKE") == "1"
	type lifecycleObservation struct {
		PurchaseState, AttemptState                             string
		EventID, EventType, ProviderStatus, InboxStatus, Reason string
		VerifiedSignature, CurrencyMatches                      bool
		AmountCheck                                             string
		Refunded                                                int64
	}
	waitState := func(state string, refunded int64, eventType, objectID string, expectedRefundMinor int64) {
		t.Helper()
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		var previous *lifecycleObservation
		for {
			var got lifecycleObservation
			err := database.WithContext(ctx).Raw(`
                SELECT p.state AS purchase_state, a.state AS attempt_state, a.refunded_minor AS refunded,
                    COALESCE(last.provider_event_id,'') AS event_id, COALESCE(last.event_type,'') AS event_type,
                    COALESCE(last.payment_status,'') AS provider_status, COALESCE(last.verified_signature,false) AS verified_signature,
                    COALESCE(last.processing_state,'') AS inbox_status, COALESCE(last.processing_reason,'') AS reason,
                    CASE WHEN last.provider_event_id IS NULL THEN 'event_not_seen'
                         WHEN last.object_amount_minor IS NULL THEN 'amount_missing'
                         WHEN last.event_type LIKE 'refund.%' THEN
                            CASE WHEN last.object_amount_minor = ? THEN 'refund_amount_matches' ELSE 'refund_amount_mismatch' END
                         WHEN last.object_amount_minor = a.amount_minor THEN 'payment_amount_matches'
                         ELSE 'payment_amount_mismatch'
                    END AS amount_check,
                    COALESCE(last.currency = a.currency,false) AS currency_matches
                FROM purchases p JOIN payment_attempts a ON a.purchase_id = p.id
                LEFT JOIN LATERAL (
                    SELECT e.provider_event_id,e.event_type,e.payment_status,e.verified_signature,e.object_amount_minor,e.currency,
                        i.processing_state,i.processing_reason
                    FROM provider_events e JOIN inbox i ON i.provider_event_id = e.id
                    WHERE e.provider = 'stripe' AND e.origin = 'stripe_sandbox'
                        AND e.provider_payment_id = a.provider_payment_id AND e.event_type LIKE ?
                        AND (? = '' OR e.provider_object_id = ?)
                    ORDER BY e.received_at DESC, e.id DESC LIMIT 1
                ) last ON true
                WHERE p.id = ? AND a.provider_payment_id = ?
            `, expectedRefundMinor, eventType, objectID, objectID, purchaseID, created.ProviderID).Scan(&got).Error
			if err != nil {
				if ctx.Err() != nil {
					t.Fatalf("timed out waiting for lifecycle state %s; last observation: %+v", state, previous)
				}
				t.Fatalf("could not query lifecycle state %s; verify database migrations", state)
			}
			if previous == nil || *previous != got {
				t.Logf("lifecycle expected=%s observed=%+v", state, got)
				previous = &got
			}
			if got.PurchaseState == state && got.Refunded == refunded && got.InboxStatus == "processed" && got.VerifiedSignature {
				if !got.CurrencyMatches || (got.AmountCheck != "payment_amount_matches" && got.AmountCheck != "refund_amount_matches") {
					t.Fatalf("processed event has inconsistent binding evidence: %+v", got)
				}
				return
			}
			if got.InboxStatus == "ignored" || got.InboxStatus == "needs_review" {
				t.Fatalf("lifecycle worker did not apply event: %+v; check merchant and worker build versions", got)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for lifecycle state %s; last observation: %+v", state, got)
			case <-ticker.C:
			}
		}
	}
	if lifecycle {
		_, err := sandbox.ConfirmTestDecline(ctx, created.ProviderID, id+"-decline")
		var decline *stripe.HTTPStatusError
		if !errors.As(err, &decline) || decline.StatusCode != http.StatusPaymentRequired {
			t.Fatalf("expected Stripe HTTP 402 for test decline: %v", err)
		}
		declined, err := sandbox.RetrievePayment(ctx, created.ProviderID)
		if err != nil || declined.ProviderID != created.ProviderID || declined.Status != "requires_payment_method" {
			t.Fatal("could not verify declined test payment")
		}
		t.Logf("sandbox payment=%s confirm_http_status=%d provider_status=%s", created.ProviderID, decline.StatusCode, declined.Status)
		waitState("payment_failed", 0, "payment_intent.payment_failed", "", 0)
	}
	confirmed, err := sandbox.ConfirmTestVisa(ctx, created.ProviderID, id+"-confirm")
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.Status != "succeeded" || confirmed.AmountMinor != 2500 || confirmed.Currency != "usd" {
		t.Fatalf("unexpected sandbox confirmation status %q", confirmed.Status)
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		var observed struct{ Events, Processed, Receipts int64 }
		row := database.WithContext(ctx).Raw(`
            SELECT count(*) AS events, count(*) FILTER (WHERE i.processing_state = 'processed') AS processed,
                (SELECT count(*) FROM business_effects WHERE purchase_id = ? AND effect_type = 'sandbox_receipt'
                 AND state = 'completed') AS receipts
            FROM provider_events e JOIN inbox i ON i.provider_event_id = e.id
            WHERE e.provider_payment_id = ? AND e.provider = 'stripe' AND e.origin = 'stripe_sandbox'
              AND e.verified_signature AND e.event_type = 'payment_intent.succeeded'
        `, purchaseID, created.ProviderID).Scan(&observed)
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for signed webhook persistence and worker fulfillment")
		}
		if row.Error != nil {
			t.Fatal("could not read webhook and worker results")
		}
		if observed.Processed > 0 {
			if observed.Events != 1 || observed.Receipts != 1 {
				t.Fatalf("expected one persisted event and receipt, got %+v", observed)
			}
			if lifecycle {
				for i, step := range []struct {
					amount, total int64
					state         string
				}{
					{1000, 1000, "partially_refunded"}, {1500, 2500, "refunded"},
				} {
					charge, err := sandbox.RetrieveCapturedCharge(ctx, created.ProviderID)
					if err != nil {
						t.Fatalf("capture before refund %d: %v", i, err)
					}
					t.Logf("refund_step=%d provider_status=%s charge_id=%s captured_minor=%d refunded_minor=%d currency=%s",
						i, charge.PaymentStatus, charge.ID, charge.CapturedMinor, charge.RefundedMinor, charge.Currency)
					if charge.CapturedMinor != confirmed.AmountMinor || charge.Currency != confirmed.Currency ||
						charge.RefundedMinor != step.total-step.amount || step.amount > charge.CapturedMinor-charge.RefundedMinor {
						t.Fatal("unexpected captured or refundable amount")
					}
					refund, err := sandbox.Refund(ctx, provider.RefundRequest{
						PaymentID: created.ProviderID, AmountMinor: step.amount, IdempotencyKey: fmt.Sprintf("%s-refund-%d", id, i),
					})
					if err != nil || refund.RefundID == "" {
						t.Fatalf("sandbox refund %d: %v", i, err)
					}
					t.Logf("refund_step=%d http_status=%d charge_id=%s refund_id=%s refund_status=%s",
						i, refund.HTTPStatus, refund.ChargeID, refund.RefundID, refund.Status)
					if refund.AmountMinor != step.amount || refund.Currency != charge.Currency || refund.ChargeID != charge.ID ||
						refund.Status == "failed" || refund.Status == "canceled" {
						t.Fatal("refund response did not match the expected charge or current state")
					}
					waitState(step.state, step.total, "refund.%", refund.RefundID, step.amount)
					settled, err := sandbox.RetrieveCapturedCharge(ctx, created.ProviderID)
					if err != nil || settled.ID != charge.ID || settled.RefundedMinor != step.total {
						t.Fatalf("Stripe charge total does not match processed refund %s: %v", refund.RefundID, err)
					}
				}
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for webhook and worker: %+v", observed)
		case <-ticker.C:
		}
	}
}
