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

func TestSandboxManagedManualCapture(t *testing.T) {
	if os.Getenv("INTENTGUARD_STRIPE_MANAGED_SMOKE") != "1" {
		t.Skip("requires opt-in sandbox, prepared quotes, merchant and worker")
	}
	cfg, err := config.FromEnv()
	if err != nil || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Fatal("explicit test database required")
	}
	cfg.LogLevel = "silent"
	database, err := db.New(cfg)
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	defer database.Close()
	sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
	if err != nil {
		t.Fatal(err)
	}
	api := stripe.SandboxCheckout{SandboxProvider: sandbox}
	for _, test := range []struct {
		name, env string
		partial   bool
	}{
		{"full", "INTENTGUARD_STRIPE_MANAGED_FULL_PURCHASE", false},
		{"partial", "INTENTGUARD_STRIPE_MANAGED_PARTIAL_PURCHASE", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			purchase := os.Getenv(test.env)
			if purchase == "" {
				t.Fatalf("set %s to a fresh approved quote", test.env)
			}
			var quote struct {
				Total, FirstUnit int64
				Key              string
			}
			r := database.WithContext(ctx).Raw(`
                SELECT q.amount_minor AS total,q.request_key AS key,
                  (SELECT unit_price_minor FROM approved_quote_lines WHERE purchase_id=q.purchase_id
                   ORDER BY item_id COLLATE "C" LIMIT 1) AS first_unit
                FROM approved_quotes q WHERE q.purchase_id=?
            `, purchase).Scan(&quote)
			if r.Error != nil || r.RowsAffected != 1 {
				t.Fatal("approved quote unavailable")
			}
			target := quote.Total
			if test.partial {
				target = quote.FirstUnit
				if target <= 0 || target >= quote.Total {
					t.Fatal("partial fixture needs at least two units")
				}
			}
			created, err := database.RequestApprovedPayment(ctx, api, purchase)
			if err != nil || created.CaptureMethod != "manual" {
				t.Fatalf("manual sandbox creation: %v", err)
			}
			confirmation, err := database.DispatchApprovedPayment(ctx, api, purchase, "confirm", 0)
			if err != nil || confirmation.Status != "requires_capture" {
				t.Fatalf("sandbox confirmation: %v", err)
			}
			captured, err := database.DispatchApprovedPayment(ctx, api, purchase, "capture", target)
			if err != nil || captured.Status != "succeeded" || captured.CapturedMinor != target {
				t.Fatalf("sandbox capture: %v", err)
			}
			await := func(state string) {
				t.Helper()
				ticker := time.NewTicker(500 * time.Millisecond)
				defer ticker.Stop()
				for {
					seen, err := database.ObservePurchaseQuiescence(ctx, purchase)
					if err == nil && seen.State == state && seen.Satisfied() {
						return
					}
					select {
					case <-ctx.Done():
						t.Fatalf("managed purchase did not reach %s: %+v", state, seen)
					case <-ticker.C:
					}
				}
			}
			await("succeeded")
			checked, err := database.ReconcileCapturedPurchase(ctx, api, purchase)
			if err != nil || checked.Status != "matched" {
				t.Fatalf("captured ledger reconciliation: %+v %v", checked, err)
			}
			refund, err := sandbox.Refund(ctx, provider.RefundRequest{PaymentID: captured.ProviderID, AmountMinor: target, IdempotencyKey: quote.Key + "-managed-refund"})
			if err != nil || refund.AmountMinor != target {
				t.Fatalf("sandbox refund: %v", err)
			}
			await("refunded")
			checked, err = database.ReconcileCapturedPurchase(ctx, api, purchase)
			if err != nil || checked.Status != "matched" || checked.LocalNetMinor != 0 {
				t.Fatalf("refunded ledger reconciliation: %+v %v", checked, err)
			}
			t.Logf("managed sandbox capture and refund matched: captured_minor=%d currency=%s", target, captured.Currency)
		})
	}
}
