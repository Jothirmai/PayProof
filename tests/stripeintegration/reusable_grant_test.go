package stripeintegration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider/stripe"
)

func TestSandboxManagedReusableGrant(t *testing.T) {
	runManagedGrantSandbox(t, "INTENTGUARD_STRIPE_GRANT_SMOKE", false, false)
}

func TestSandboxManagedMerchantIsolation(t *testing.T) {
	runManagedGrantSandbox(t, "INTENTGUARD_STRIPE_MERCHANT_ISOLATION_SMOKE", true, false)
}

func TestSandboxManagedAmountCeiling(t *testing.T) {
	runManagedGrantSandbox(t, "INTENTGUARD_STRIPE_AMOUNT_CEILING_SMOKE", false, true)
}

func TestSandboxManagedCartConsistency(t *testing.T) {
	runManagedGrantSandbox(t, "INTENTGUARD_STRIPE_CART_CONSISTENCY_SMOKE", false, true)
}

func runManagedGrantSandbox(t *testing.T, flag string, isolateMerchant, includeComponents bool) {
	t.Helper()
	database, api := openManagedSandbox(t, flag)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	grant := os.Getenv("INTENTGUARD_STRIPE_GRANT_ID")
	if _, err := uuid.Parse(grant); err != nil {
		t.Fatal("set INTENTGUARD_STRIPE_GRANT_ID to a prepared grant UUID")
	}
	var binding struct {
		Currency, StripeAccountID, MerchantID       string
		CeilingMinor, ReservedMinor, CommittedMinor int64
	}
	r := database.WithContext(ctx).Raw("SELECT currency,stripe_account_id,merchant_id,ceiling_minor,reserved_minor,committed_minor FROM reusable_payment_grants WHERE id=?", grant).Scan(&binding)
	if r.Error != nil || r.RowsAffected != 1 || binding.Currency != "usd" || binding.CeilingMinor != 3000 || binding.ReservedMinor != 3000 || binding.CommittedMinor != 0 {
		t.Fatal("prepare a fresh USD grant with ceiling=3000, reserved=3000 and committed=0")
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil || account != binding.StripeAccountID {
		t.Fatal("sandbox account does not match grant")
	}
	var quotes []struct {
		PurchaseID                         string
		ApprovedMinor                      int64
		TaxMinor, ShippingMinor, FeesMinor int64
		Fresh                              bool
	}
	if err := database.WithContext(ctx).Raw(`SELECT a.purchase_id,a.approved_minor,q.tax_minor,q.shipping_minor,q.fees_minor,
		 p.state='pending' AND i.status='APPROVED' AND a.captured_minor IS NULL
		 AND approved_cart_is_valid(p.id)
		 AND q.stripe_account_id=g.stripe_account_id AND i.stripe_account_id=q.stripe_account_id
		 AND q.merchant_id=g.merchant_id AND i.merchant_id=q.merchant_id AND q.currency=g.currency AND i.currency=q.currency
		 AND q.amount_minor=a.approved_minor AND i.max_total_minor>=q.amount_minor
		 AND LEAST(q.expires_at,i.expires_at,g.expires_at)>clock_timestamp()+interval '3 minutes'
		 AND NOT EXISTS (SELECT 1 FROM approvals x WHERE x.intent_id=i.id AND (x.revoked_at IS NOT NULL OR x.status='REVOKED'))
		 AND NOT EXISTS (SELECT 1 FROM payment_requests x WHERE x.request_key=q.request_key)
		 AND NOT EXISTS (SELECT 1 FROM payment_attempts x WHERE x.purchase_id=p.id)
		 AND NOT EXISTS (SELECT 1 FROM approved_payment_dispatches x WHERE x.purchase_id=p.id) AS fresh
		 FROM reusable_grant_allocations a JOIN reusable_payment_grants g ON g.id=a.grant_id
		 JOIN approved_quotes q ON q.purchase_id=a.purchase_id JOIN purchases p ON p.id=q.purchase_id JOIN intents i ON i.id=p.intent_id
		 JOIN quote_approval_claims c ON c.purchase_id=p.id AND c.intent_id=i.id
		 WHERE a.grant_id=? ORDER BY a.purchase_id`, grant).Scan(&quotes).Error; err != nil || len(quotes) != 2 {
		t.Fatal("grant requires exactly two managed quotes")
	}
	for _, quote := range quotes {
		if !quote.Fresh || quote.ApprovedMinor != 1500 {
			t.Fatalf("purchase %s needs a fresh, unrevoked 1500 USD quote with at least three minutes remaining", quote.PurchaseID)
		}
		if includeComponents && (quote.TaxMinor != 100 || quote.ShippingMinor != 120 || quote.FeesMinor != 80) {
			t.Fatal("prepare amount-ceiling fixtures with -IncludePayableComponents")
		}
	}
	var stocked bool
	if err := database.WithContext(ctx).Raw(`SELECT NOT EXISTS (
		SELECT 1 FROM reusable_grant_allocations a JOIN approved_quote_lines l ON l.purchase_id=a.purchase_id
		LEFT JOIN sandbox_inventory s ON s.merchant_id=? AND s.item_id=l.item_id
		WHERE a.grant_id=? GROUP BY l.item_id,s.available HAVING COALESCE(s.available,0)<sum(l.quantity))`, binding.MerchantID, grant).Scan(&stocked).Error; err != nil || !stocked {
		t.Fatal("insufficient combined inventory for the two grant quotes")
	}
	verifyGrantReceiver(t, ctx, database, account)
	var foreign stripe.SandboxCheckout
	if isolateMerchant {
		other, err := stripe.NewSandboxProvider(os.Getenv("INTENTGUARD_STRIPE_OTHER_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			t.Fatal("merchant isolation requires a test-mode key from a second sandbox account")
		}
		foreign = stripe.SandboxCheckout{SandboxProvider: other}
		otherAccount, err := foreign.AuthenticatedAccount(ctx)
		if err != nil || otherAccount == account {
			t.Fatal("could not authenticate a sandbox account distinct from the approved merchant")
		}
	}
	var providerTotal int64
	seen := make(map[string]bool)
	seenCharges := make(map[string]bool)
	for _, quote := range quotes {
		if isolateMerchant {
			if _, err := database.RequestApprovedPayment(ctx, foreign, quote.PurchaseID); !errors.Is(err, db.ErrQuoteMismatch) {
				t.Fatalf("foreign sandbox checkout was not rejected: %v", err)
			}
		}
		payment, err := database.RequestApprovedPayment(ctx, api, quote.PurchaseID)
		if err != nil || payment.ProviderID == "" || payment.CaptureMethod != "manual" || payment.AmountMinor != quote.ApprovedMinor || payment.Currency != binding.Currency || seen[payment.ProviderID] {
			t.Fatalf("unexpected sandbox checkout evidence: %v", err)
		}
		seen[payment.ProviderID] = true
		if replay, err := database.RequestApprovedPayment(ctx, api, quote.PurchaseID); err != nil || replay.ProviderID != payment.ProviderID {
			t.Fatalf("checkout replay did not recover its original PaymentIntent: %v", err)
		}
		if isolateMerchant {
			if _, err := database.DispatchApprovedPayment(ctx, foreign, quote.PurchaseID, "confirm", 0); !errors.Is(err, db.ErrQuoteMismatch) {
				t.Fatalf("foreign sandbox confirmation was not rejected: %v", err)
			}
		}
		if confirmation, err := database.DispatchApprovedPayment(ctx, api, quote.PurchaseID, "confirm", 0); err != nil || confirmation.ProviderID != payment.ProviderID || confirmation.Status != "requires_capture" {
			t.Fatalf("confirm authorized grant checkout: %v", err)
		}
		if isolateMerchant {
			if _, err := database.DispatchApprovedPayment(ctx, foreign, quote.PurchaseID, "capture", quote.ApprovedMinor); !errors.Is(err, db.ErrQuoteMismatch) {
				t.Fatalf("foreign sandbox capture was not rejected: %v", err)
			}
		}
		if _, err := database.DispatchApprovedPayment(ctx, api, quote.PurchaseID, "capture", quote.ApprovedMinor+1); !errors.Is(err, db.ErrQuoteMismatch) {
			t.Fatalf("over-ceiling capture was not rejected: %v", err)
		}
		if includeComponents {
			for _, wrongAmount := range []int64{1200, 1499} {
				if _, err := database.DispatchApprovedPayment(ctx, api, quote.PurchaseID, "capture", wrongAmount); !errors.Is(err, db.ErrQuoteMismatch) {
					t.Fatalf("capture inconsistent with approved cart was not rejected: amount=%d %v", wrongAmount, err)
				}
			}
		}
		if capture, err := database.DispatchApprovedPayment(ctx, api, quote.PurchaseID, "capture", quote.ApprovedMinor); err != nil || capture.ProviderID != payment.ProviderID || capture.Status != "succeeded" || capture.CapturedMinor != quote.ApprovedMinor {
			t.Fatalf("capture authorized grant checkout: %v", err)
		}
		waitSandboxEvidence(t, ctx, "managed grant capture settlement", func() bool {
			var webhook struct {
				Account, State, Reason string
				Signed                 bool
			}
			r := database.WithContext(ctx).Raw(`SELECT COALESCE(e.stripe_account_id,'') AS account,e.verified_signature AS signed,
			 i.processing_state AS state,COALESCE(i.processing_reason,'') AS reason FROM provider_events e JOIN inbox i ON i.provider_event_id=e.id
			 WHERE e.provider='stripe' AND e.provider_payment_id=? AND e.event_type='payment_intent.succeeded' ORDER BY e.received_at DESC LIMIT 1`, payment.ProviderID).Scan(&webhook)
			if r.Error != nil {
				t.Fatalf("read capture webhook: %v", r.Error)
			}
			if r.RowsAffected == 0 {
				return false
			}
			if !webhook.Signed || webhook.Account != account || webhook.State == "needs_review" {
				t.Fatalf("success webhook rejected: signed=%v account=%q expected=%q inbox=%s reason=%s", webhook.Signed, webhook.Account, account, webhook.State, webhook.Reason)
			}
			state, err := database.ObservePurchaseQuiescence(ctx, quote.PurchaseID)
			return err == nil && webhook.State == "processed" && state.State == "succeeded" && state.Satisfied()
		})
		charge, err := api.RetrieveCapturedCharge(ctx, payment.ProviderID)
		if err != nil || charge.ID == "" || seenCharges[charge.ID] || charge.CapturedMinor != quote.ApprovedMinor || charge.RefundedMinor != 0 || charge.Currency != binding.Currency || charge.CapturedMinor > binding.CeilingMinor-providerTotal {
			t.Fatalf("independently retrieved charge violates grant budget: %v", err)
		}
		seenCharges[charge.ID] = true
		providerTotal += charge.CapturedMinor
		t.Logf("purchase=%s payment=%s charge=%s captured=%d usd", quote.PurchaseID, payment.ProviderID, charge.ID, charge.CapturedMinor)
	}
	var consistent bool
	if err := database.WithContext(ctx).Raw(`SELECT reserved_minor=0 AND committed_minor=? AND ceiling_minor=? FROM reusable_payment_grants WHERE id=?`, providerTotal, providerTotal, grant).Scan(&consistent).Error; err != nil || !consistent {
		t.Fatalf("independent provider total did not match the exact durable budget: %v", err)
	}
	t.Logf("grant=%s ceiling=%d committed=%d reserved=0", grant, binding.CeilingMinor, providerTotal)
}

func verifyGrantReceiver(t *testing.T, parent context.Context, database *db.DB, account string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	id := "evt_bnd08_preflight_" + uuid.NewString()
	ts := time.Now().Unix()
	body := []byte(fmt.Sprintf(`{"id":%q,"object":"event","type":"intentguard.preflight","livemode":false,"created":%d,"data":{"object":{"id":%q,"object":"intentguard_preflight"}}}`, id, ts, id))
	mac := hmac.New(sha256.New, []byte(os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET")))
	fmt.Fprintf(mac, "%d.", ts)
	mac.Write(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:8090/v1/webhooks/stripe", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%x", ts, mac.Sum(nil)))
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		t.Fatalf("receiver preflight failed: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("receiver preflight HTTP %d; check listener signing secret and receiver database", response.StatusCode)
	}
	waitSandboxEvidence(t, ctx, "receiver preflight in the worker database", func() bool {
		var probe struct {
			Account, State string
			Signed         bool
		}
		r := database.WithContext(ctx).Raw(`SELECT COALESCE(e.stripe_account_id,'') AS account,e.verified_signature AS signed,i.processing_state AS state
		 FROM provider_events e JOIN inbox i ON i.provider_event_id=e.id WHERE e.provider='stripe' AND e.provider_event_id=?`, id).Scan(&probe)
		if r.Error != nil {
			t.Fatalf("read receiver preflight: %v", r.Error)
		}
		if r.RowsAffected == 0 {
			return false
		}
		if !probe.Signed || probe.Account != account {
			t.Fatalf("receiver preflight account=%q expected=%q; set INTENTGUARD_STRIPE_WEBHOOK_DIRECT_ACCOUNT in the receiver shell and restart it", probe.Account, account)
		}
		return probe.State == "ignored"
	})
}
