package stripeintegration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/db"
)

func TestSandboxManagedApprovalExpiry(t *testing.T) {
	database, api := openManagedSandbox(t, "INTENTGUARD_STRIPE_APPROVAL_EXPIRY_SMOKE")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	grant := os.Getenv("INTENTGUARD_STRIPE_GRANT_ID")
	if _, err := uuid.Parse(grant); err != nil {
		t.Fatal("fresh expiry grant required")
	}
	var fixtures []struct{ PurchaseID, Account string }
	if err := database.WithContext(ctx).Raw(`SELECT p.id AS purchase_id,q.stripe_account_id AS account
		FROM reusable_grant_allocations a JOIN reusable_payment_grants g ON g.id=a.grant_id
		JOIN purchases p ON p.id=a.purchase_id JOIN approved_quotes q ON q.purchase_id=p.id
		JOIN intents i ON i.id=p.intent_id
		WHERE g.id=? AND g.ceiling_minor=4500 AND g.reserved_minor=4500 AND g.committed_minor=0
		AND i.agent_id='bnd08-fixture' AND p.state='pending' AND q.amount_minor=1500 AND q.currency='usd'
		AND NOT EXISTS (SELECT 1 FROM payment_requests WHERE request_key=q.request_key) ORDER BY p.id`, grant).Scan(&fixtures).Error; err != nil || len(fixtures) != 3 {
		t.Fatal("prepare fresh -IncludeExpiryCases fixtures")
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil {
		t.Fatal("could not authenticate Stripe sandbox")
	}
	for _, f := range fixtures {
		if f.Account != account {
			t.Fatal("wrong Stripe account")
		}
	}
	verifyGrantReceiver(t, ctx, database, account)
	expire := func(purchase string) {
		t.Helper()
		r := database.WithContext(ctx).Exec(`UPDATE intents i SET expires_at=clock_timestamp()
			FROM purchases p WHERE p.intent_id=i.id AND p.id=? AND i.agent_id='bnd08-fixture'`, purchase)
		if r.Error != nil || r.RowsAffected != 1 {
			t.Fatal("could not shorten isolated test intent expiry")
		}
	}
	for index, f := range fixtures {
		payment, err := database.RequestApprovedPayment(ctx, api, f.PurchaseID)
		if err != nil {
			t.Fatalf("fixture checkout: %v", err)
		}
		if index == 0 {
			expire(f.PurchaseID)
			if _, err := database.DispatchApprovedPayment(ctx, api, f.PurchaseID, "confirm", 0); !errors.Is(err, db.ErrQuoteMismatch) {
				t.Fatalf("expired confirmation: %v", err)
			}
		} else {
			if _, err := database.DispatchApprovedPayment(ctx, api, f.PurchaseID, "confirm", 0); err != nil {
				t.Fatal(err)
			}
			if index == 1 {
				expire(f.PurchaseID)
				if _, err := database.DispatchApprovedPayment(ctx, api, f.PurchaseID, "capture", 1500); !errors.Is(err, db.ErrQuoteMismatch) {
					t.Fatalf("expired capture: %v", err)
				}
			} else {
				if _, err := database.DispatchApprovedPayment(ctx, api, f.PurchaseID, "capture", 1500); err != nil {
					t.Fatal(err)
				}
				expire(f.PurchaseID)
				if recovered, err := database.DispatchApprovedPayment(ctx, api, f.PurchaseID, "capture", 1500); err != nil || recovered.ProviderID != payment.ProviderID {
					t.Fatalf("post-expiry read-only recovery: %v", err)
				}
			}
		}
		providerPayment, err := api.RetrievePayment(ctx, payment.ProviderID)
		if err != nil {
			t.Fatal(err)
		}
		wantStatus := []string{"requires_payment_method", "requires_capture", "succeeded"}[index]
		wantCaptured := []int64{0, 0, 1500}[index]
		if providerPayment.Status != wantStatus || providerPayment.CapturedMinor != wantCaptured {
			t.Fatalf("unexpected Stripe disposition: %s %d", providerPayment.Status, providerPayment.CapturedMinor)
		}
		var sends int64
		if err := database.WithContext(ctx).Raw(`SELECT count(*) FROM payment_dispatch_expiry_journal WHERE purchase_id=? AND phase='transport_gate'`, f.PurchaseID).Scan(&sends).Error; err != nil || sends != int64(index) {
			t.Fatalf("unexpected journaled POST gates: %d %v", sends, err)
		}
		if index == 2 {
			charge, err := api.RetrieveCapturedCharge(ctx, payment.ProviderID)
			if err != nil || charge.CapturedMinor != 1500 {
				t.Fatalf("independent charge evidence: %v", err)
			}
			waitSandboxEvidence(t, ctx, "signed capture settlement", func() bool {
				var count int64
				r := database.WithContext(ctx).Raw(`SELECT count(*) FROM provider_events e JOIN inbox x ON x.provider_event_id=e.id
					JOIN ledger_entries l ON l.source_ref=e.provider_payment_id AND l.entry_type='capture' AND l.amount_minor=1500
					WHERE e.provider_payment_id=? AND e.verified_signature AND e.stripe_account_id=? AND e.event_type='payment_intent.succeeded' AND x.processing_state='processed'`, payment.ProviderID, account).Scan(&count)
				return r.Error == nil && count == 1
			})
		}
	}
}
