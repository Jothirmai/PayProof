package stripeintegration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
)

func TestSandboxManagedLineItemLimits(t *testing.T) {
	database, api := openManagedSandbox(t, "INTENTGUARD_STRIPE_LINE_ITEMS_SMOKE")
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
	defer cancel()
	grant := os.Getenv("INTENTGUARD_STRIPE_GRANT_ID")
	if _, err := uuid.Parse(grant); err != nil {
		t.Fatal("fresh grant ID required")
	}
	var account string
	r := database.WithContext(ctx).Raw(`SELECT stripe_account_id FROM reusable_payment_grants
		WHERE id=? AND currency='usd' AND reserved_minor=3000 AND committed_minor=0 AND expires_at>clock_timestamp()+interval '3 minutes'`, grant).Scan(&account)
	if r.Error != nil || r.RowsAffected != 1 {
		t.Fatal("fresh reusable grant required")
	}
	if actual, err := api.AuthenticatedAccount(ctx); err != nil || actual != account {
		t.Fatal("sandbox account does not match grant")
	}
	var purchases []string
	if err := database.WithContext(ctx).Raw(`SELECT p.id FROM reusable_grant_allocations a JOIN purchases p ON p.id=a.purchase_id
		JOIN approved_quotes q ON q.purchase_id=p.id JOIN intents i ON i.id=p.intent_id
		WHERE a.grant_id=? AND p.state='pending' AND q.amount_minor=1500
		AND LEAST(q.expires_at,i.expires_at)>clock_timestamp()+interval '3 minutes'
		AND approved_cart_is_valid(p.id) AND cart_respects_intent_products(p.id,i.id)
		AND NOT EXISTS (SELECT 1 FROM payment_requests WHERE request_key=q.request_key)
		AND (SELECT count(*) FROM approved_quote_lines l JOIN intent_product_limits b ON b.intent_id=i.id AND b.item_id=l.item_id
		 WHERE l.purchase_id=p.id AND l.quantity=1 AND b.max_quantity=1 AND
		 ((l.item_id='bnd08-addon' AND l.unit_price_minor=800) OR (l.item_id='bnd08-unit' AND l.unit_price_minor=700)))=2
		ORDER BY p.id`, grant).Scan(&purchases).Error; err != nil || len(purchases) != 2 {
		t.Fatal("prepare fresh -IncludeLineItems fixtures")
	}
	verifyGrantReceiver(t, ctx, database, account)
	seen := map[string]bool{}
	for _, purchase := range purchases {
		payment, err := database.RequestApprovedPayment(ctx, api, purchase)
		if err != nil || payment.ProviderID == "" || seen[payment.ProviderID] || payment.AmountMinor != 1500 {
			t.Fatalf("checkout: %v", err)
		}
		seen[payment.ProviderID] = true
		if p, err := database.DispatchApprovedPayment(ctx, api, purchase, "confirm", 0); err != nil || p.Status != "requires_capture" {
			t.Fatalf("confirm: %v", err)
		}
		if _, err := database.DispatchApprovedPayment(ctx, api, purchase, "capture", 700); !errors.Is(err, db.ErrQuoteMismatch) {
			t.Fatalf("noncanonical item capture accepted: %v", err)
		}
		if p, err := database.DispatchApprovedPayment(ctx, api, purchase, "capture", 800); err != nil || p.Status != "succeeded" || p.CapturedMinor != 800 {
			t.Fatalf("capture approved prefix: %v", err)
		}
		waitSandboxEvidence(t, ctx, "signed capture and exact entitlement", func() bool {
			var match int64
			if err := database.WithContext(ctx).Raw(`SELECT count(*) FROM provider_events e JOIN inbox x ON x.provider_event_id=e.id
				WHERE e.provider_payment_id=? AND e.event_type='payment_intent.succeeded' AND e.verified_signature
				AND e.stripe_account_id=? AND e.amount_received_minor=800 AND x.processing_state='processed' AND x.attempt_count=1`, payment.ProviderID, account).Scan(&match).Error; err != nil {
				t.Fatal(err)
			}
			return match == 1
		})
		var exact bool
		if err := database.WithContext(ctx).Raw(`SELECT count(*)=1 AND COALESCE(bool_and(item_id='bnd08-addon' AND quantity=1),false)
			FROM local_entitlement_items WHERE purchase_id=?`, purchase).Scan(&exact).Error; err != nil || !exact {
			t.Fatal("unexpected persisted item allocation")
		}
		var releaseID string
		waitSandboxEvidence(t, ctx, "classified uncaptured remainder", func() bool {
			var result struct{ RefundID string }
			r := database.WithContext(ctx).Raw(`SELECT e.refund_id FROM stripe_refund_balance_evidence e
				JOIN payment_attempts a ON a.id=e.payment_attempt_id JOIN purchases p ON p.id=a.purchase_id
				WHERE a.purchase_id=? AND e.category='partial_capture_reversal' AND e.amount_minor=700
				AND a.refunded_minor=0 AND p.state='succeeded'`, purchase).Scan(&result)
			if r.Error != nil {
				t.Fatal(r.Error)
			}
			releaseID = result.RefundID
			return r.RowsAffected == 1
		})
		release, err := api.RetrieveRefundBalance(ctx, releaseID)
		if err != nil || release.RefundID != releaseID || release.PaymentID != payment.ProviderID || release.Category != "partial_capture_reversal" || release.AmountMinor != 700 || release.Currency != "usd" {
			t.Fatalf("independent authorization release verification failed: %v", err)
		}
		charge, err := api.RetrieveCapturedCharge(ctx, payment.ProviderID)
		if err := checkLineItemCaptureEvidence(charge, release, err); err != nil {
			t.Fatalf("purchase=%s payment=%s: %v", purchase, payment.ProviderID, err)
		}
		t.Logf("purchase=%s payment=%s charge=%s captured_minor=800 item=bnd08-addon quantity=1", purchase, payment.ProviderID, charge.ID)
	}
	var exact bool
	if err := database.WithContext(ctx).Raw(`SELECT committed_minor=1600 AND reserved_minor=0 FROM reusable_payment_grants WHERE id=?`, grant).Scan(&exact).Error; err != nil || !exact {
		t.Fatal("incorrect partial capture grant settlement")
	}
}

func checkLineItemCaptureEvidence(charge provider.CapturedCharge, release provider.RefundBalanceEvidence, retrievalErr error) error {
	if retrievalErr != nil {
		return fmt.Errorf("independent charge retrieval failed: %w", retrievalErr)
	}
	if charge.ID == "" || charge.CapturedMinor != 800 || charge.RefundedMinor != 700 || charge.Currency != "usd" ||
		release.Category != "partial_capture_reversal" || release.ChargeID != charge.ID || release.Currency != charge.Currency || release.AmountMinor != charge.RefundedMinor || release.BalanceID == "" {
		return fmt.Errorf("independent charge %s: captured_minor=%d refunded_minor=%d currency=%q; expected 800 captured and 700 covered exclusively by verified reversal evidence",
			charge.ID, charge.CapturedMinor, charge.RefundedMinor, charge.Currency)
	}
	return nil
}

func TestLineItemCaptureEvidenceReportsNonzeroRefund(t *testing.T) {
	charge := provider.CapturedCharge{ID: "ch_fixture", CapturedMinor: 800, RefundedMinor: 700, Currency: "usd"}
	release := provider.RefundBalanceEvidence{ChargeID: charge.ID, AmountMinor: 700, Currency: "usd", BalanceID: "txn_fixture", Category: "refund"}
	err := checkLineItemCaptureEvidence(charge, release, nil)
	if err == nil || err.Error() != `independent charge ch_fixture: captured_minor=800 refunded_minor=700 currency="usd"; expected 800 captured and 700 covered exclusively by verified reversal evidence` {
		t.Fatalf("unexpected evidence diagnostic: %v", err)
	}
	release.Category = "partial_capture_reversal"
	if err := checkLineItemCaptureEvidence(charge, release, nil); err != nil {
		t.Fatalf("valid partial capture rejected: %v", err)
	}
	lookupErr := errors.New("lookup failed")
	if err := checkLineItemCaptureEvidence(provider.CapturedCharge{}, release, lookupErr); !errors.Is(err, lookupErr) {
		t.Fatalf("retrieval failure was not preserved: %v", err)
	}
}
