package stripeintegration

import (
	"context"
	"os"
	"testing"
	"time"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

func openManagedSandbox(t *testing.T, flag string) (*db.DB, stripe.SandboxCheckout) {
	t.Helper()
	if os.Getenv(flag) != "1" {
		t.Skip("requires explicit Stripe sandbox opt-in")
	}
	cfg, err := config.FromEnv()
	if err != nil || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Fatal("explicit sandbox database required")
	}
	cfg.LogLevel = "silent"
	database, err := db.New(cfg)
	if err != nil {
		t.Fatal("could not connect to sandbox database")
	}
	t.Cleanup(func() { database.Close() })
	api, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
	if err != nil {
		t.Fatal(err)
	}
	return database, stripe.SandboxCheckout{SandboxProvider: api}
}

func waitSandboxEvidence(t *testing.T, ctx context.Context, description string, check func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for !check() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", description)
		case <-ticker.C:
		}
	}
}

func TestSandboxManagedCancellation(t *testing.T) {
	database, api := openManagedSandbox(t, "INTENTGUARD_STRIPE_CANCELLATION_SMOKE")
	purchase := os.Getenv("INTENTGUARD_STRIPE_CANCELLATION_PURCHASE")
	if purchase == "" {
		t.Fatal("prepare a fresh managed cancellation quote")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	created, err := database.RequestApprovedPayment(ctx, api, purchase)
	if err != nil {
		t.Fatal(err)
	}
	confirmed, err := database.DispatchApprovedPayment(ctx, api, purchase, "confirm", 0)
	if err != nil || confirmed.Status != "requires_capture" || confirmed.ProviderID != created.ProviderID {
		t.Fatalf("sandbox confirmation: %v", err)
	}
	canceled, err := api.CancelTestPayment(ctx, created.ProviderID, "intentguard-cancel-"+purchase)
	if err != nil || canceled.Status != "canceled" {
		t.Fatalf("sandbox cancellation: %v", err)
	}
	waitSandboxEvidence(t, ctx, "signed cancellation and inventory release", func() bool {
		seen, err := database.ObservePurchaseQuiescence(ctx, purchase)
		return err == nil && seen.State == "canceled" && seen.Receipts == 0 && seen.Held == 0 && seen.Satisfied()
	})
}

type disputeCardCheckout struct{ stripe.SandboxCheckout }

func (c disputeCardCheckout) ConfirmTestVisa(ctx context.Context, id, key string) (provider.PaymentSnapshot, error) {
	return c.ConfirmTestDisputeCard(ctx, id, key)
}

func TestSandboxManagedDisputeBalanceEvidence(t *testing.T) {
	database, api := openManagedSandbox(t, "INTENTGUARD_STRIPE_DISPUTE_SMOKE")
	purchase := os.Getenv("INTENTGUARD_STRIPE_DISPUTE_PURCHASE")
	if purchase == "" {
		t.Fatal("prepare a fresh managed dispute quote")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	disputedCard := disputeCardCheckout{api}
	payment, err := database.RequestApprovedPayment(ctx, disputedCard, purchase)
	if err != nil {
		t.Fatal(err)
	}
	confirmed, err := database.DispatchApprovedPayment(ctx, disputedCard, purchase, "confirm", 0)
	if err != nil || confirmed.Status != "requires_capture" {
		t.Fatalf("dispute fixture confirmation: %v", err)
	}
	captured, err := database.DispatchApprovedPayment(ctx, disputedCard, purchase, "capture", payment.AmountMinor)
	if err != nil || captured.Status != "succeeded" {
		t.Fatalf("dispute fixture capture: %v", err)
	}
	var disputeID string
	waitSandboxEvidence(t, ctx, "signed Stripe dispute", func() bool {
		result := database.WithContext(ctx).Raw(`
            SELECT d.dispute_id FROM stripe_disputes d JOIN payment_attempts a ON a.id=d.payment_attempt_id
            WHERE a.purchase_id=? ORDER BY d.dispute_id LIMIT 1
        `, purchase).Scan(&disputeID)
		return result.Error == nil && disputeID != ""
	})
	waitSandboxEvidence(t, ctx, "authenticated Stripe dispute balance transactions", func() bool {
		observed, err := database.ReconcileDispute(ctx, api, disputeID)
		return err == nil && observed.Status == "observed" && observed.BalanceCount > 0
	})
}

func TestSandboxExistingDisputeAppealEvidence(t *testing.T) {
	database, api := openManagedSandbox(t, "INTENTGUARD_STRIPE_APPEAL_SMOKE")
	dispute := os.Getenv("INTENTGUARD_STRIPE_APPEAL_DISPUTE")
	if dispute == "" {
		t.Fatal("supply a sandbox-supported appeal already linked by signed webhook")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	observation, err := database.ReconcileDispute(ctx, api, dispute)
	if err != nil {
		t.Fatal(err)
	}
	if observation.ProviderStatus != "appeal_needs_response" && observation.ProviderStatus != "appeal_under_review" {
		t.Fatalf("fixture has no authenticated appeal status: %+v", observation)
	}
	if observation.Status != "observed" && observation.Reason != "dispute_status_requires_reconciliation" {
		t.Fatalf("unexpected appeal evidence: %+v", observation)
	}
}
