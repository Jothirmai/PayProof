package stripeintegration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
)

func TestSandboxManagedSingleUseApproval(t *testing.T) {
	database, api := openManagedSandbox(t, "INTENTGUARD_STRIPE_SINGLE_USE_SMOKE")
	recorder := &stripePOSTRecorder{}
	api.SandboxProvider = api.SandboxProvider.WithTransport(func(next http.RoundTripper) http.RoundTripper {
		recorder.next = next
		return recorder
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var fixture struct {
		Schema string
		Clean  bool
	}
	if err := database.WithContext(ctx).Raw(`SELECT current_schema() AS schema,
		current_schema() LIKE 'bnd07_%' AND NOT EXISTS (SELECT 1 FROM intents)
		AND NOT EXISTS (SELECT 1 FROM payment_requests) AS clean`).Scan(&fixture).Error; err != nil || !fixture.Clean {
		t.Fatal("fresh isolated bnd07_ schema required")
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil || account == "" || account != os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_DIRECT_ACCOUNT") {
		t.Fatal("approved direct sandbox account does not match key")
	}
	verifyGrantReceiver(t, ctx, database, account)
	const merchant = "bnd07-sandbox"
	if err := database.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	if err := database.SetInitialInventory(ctx, merchant, "unit", 2); err != nil {
		t.Fatal(err)
	}
	intent, p1, p2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	reportPath := os.Getenv("INTENTGUARD_STRIPE_SINGLE_USE_REPORT")
	if reportPath == "" {
		t.Fatal("set INTENTGUARD_STRIPE_SINGLE_USE_REPORT to a new JSON file")
	}
	reportFile, err := os.OpenFile(reportPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatalf("open transport report: %v", err)
	}
	type phaseResult struct {
		stripePhase
		Expected int  `json:"expected_posts"`
		Observed int  `json:"observed_posts"`
		Passed   bool `json:"passed"`
	}
	var results []phaseResult
	var winnerID, loserID, paymentID, chargeID string
	var verifiedSettlement, verifiedProviderIdentity bool
	t.Cleanup(func() {
		out := json.NewEncoder(reportFile)
		out.SetIndent("", "  ")
		if err := out.Encode(map[string]any{
			"schema": fixture.Schema, "approval_id": intent, "winner_purchase_id": winnerID, "loser_purchase_id": loserID,
			"candidate_purchase_ids": []string{p1, p2}, "stripe_account": account,
			"payment_intent_id": paymentID, "charge_id": chargeID,
			"correlation":   "per-call purchase and phase propagated through HTTP request context",
			"post_requests": recorder.snapshot(), "phase_assertions": results,
			"settlement_verified": verifiedSettlement, "provider_identity_verified": verifiedProviderIdentity,
			"passed": !t.Failed(),
		}); err != nil {
			t.Errorf("write transport report: %v", err)
		}
		if err := reportFile.Close(); err != nil {
			t.Errorf("close transport report: %v", err)
		}
	})
	runPhase := func(operation, purchase, expectedPath string, call func(context.Context)) {
		t.Helper()
		phase := stripePhase{Operation: operation, Purchase: purchase}
		before := len(recorder.snapshot())
		call(context.WithValue(ctx, stripePhaseKey{}, phase))
		posts := recorder.snapshot()[before:]
		result := phaseResult{stripePhase: phase, Observed: len(posts)}
		if expectedPath != "" {
			result.Expected = 1
		}
		result.Passed = len(posts) == result.Expected
		for _, post := range posts {
			result.Passed = result.Passed && post.stripePhase == phase && post.Path == expectedPath && post.KeyFingerprint != ""
		}
		results = append(results, result)
		if !result.Passed {
			t.Fatalf("%s transport assertion failed for %s: expected %d POSTs to %q, observed %d", operation, purchase, result.Expected, expectedPath, result.Observed)
		}
	}
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at) VALUES (?,'bnd07',?,'usd',1500,?,'APPROVED',now()+interval '30 minutes')`, []any{intent, merchant, []byte("bnd07")}},
		{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'unit',1)`, []any{intent}},
		{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'one','pending'),(?,?,'two','pending')`, []any{p1, intent, p2, intent}},
	} {
		if err := database.Exec(s.sql, s.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	winning := make(chan db.QuoteApproval, 8)
	var wg sync.WaitGroup
	for i := range 8 {
		purchase := []string{p1, p2}[i%2]
		wg.Add(1)
		go func() {
			defer wg.Done()
			input := db.QuoteApproval{PurchaseID: purchase, ItemID: "unit", Quantity: 1, UnitPriceMinor: 1500, RequestKey: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Minute)}
			if _, err := database.ApproveQuote(ctx, input); err == nil {
				winning <- input
			}
		}()
	}
	wg.Wait()
	if len(winning) != 1 {
		t.Fatalf("expected one winning approval, got %d", len(winning))
	}
	winner := <-winning
	loser := p1
	if winner.PurchaseID == p1 {
		loser = p2
	}
	winnerID, loserID = winner.PurchaseID, loser
	runPhase("loser_checkout", loser, "", func(phaseCtx context.Context) {
		_, err = database.RequestApprovedPayment(phaseCtx, api, loser)
	})
	if !errors.Is(err, db.ErrQuoteMismatch) {
		t.Fatalf("loser checkout was not rejected: %v", err)
	}
	var p, replay provider.PaymentSnapshot
	runPhase("winner_checkout", winnerID, "/v1/payment_intents", func(phaseCtx context.Context) {
		p, err = database.RequestApprovedPayment(phaseCtx, api, winnerID)
		paymentID = p.ProviderID
	})
	if err != nil || p.ProviderID == "" || p.Status != "requires_payment_method" {
		t.Fatalf("winner checkout: %v", err)
	}
	runPhase("winner_checkout_replay", winnerID, "", func(phaseCtx context.Context) {
		replay, err = database.RequestApprovedPayment(phaseCtx, api, winnerID)
	})
	if err != nil || replay.ProviderID != p.ProviderID {
		t.Fatalf("checkout replay: %v", err)
	}
	runPhase("winner_confirm", winnerID, "/v1/payment_intents/"+p.ProviderID+"/confirm", func(phaseCtx context.Context) {
		_, err = database.DispatchApprovedPayment(phaseCtx, api, winnerID, "confirm", 0)
	})
	if err != nil {
		t.Fatal(err)
	}
	runPhase("winner_capture", winnerID, "/v1/payment_intents/"+p.ProviderID+"/capture", func(phaseCtx context.Context) {
		replay, err = database.DispatchApprovedPayment(phaseCtx, api, winnerID, "capture", 1500)
	})
	if err != nil || replay.ProviderID != p.ProviderID || replay.Status != "succeeded" {
		t.Fatalf("capture did not return the original successful payment: %v", err)
	}
	runPhase("winner_capture_replay", winnerID, "", func(phaseCtx context.Context) {
		replay, err = database.DispatchApprovedPayment(phaseCtx, api, winnerID, "capture", 1500)
	})
	if err != nil || replay.ProviderID != p.ProviderID {
		t.Fatalf("capture recovery: %v", err)
	}
	settled, err := api.RetrievePayment(ctx, p.ProviderID)
	if err != nil || settled.ProviderID != p.ProviderID || settled.Status != "succeeded" ||
		settled.AmountMinor != 1500 || settled.CapturedMinor != 1500 || settled.Currency != "usd" {
		t.Fatalf("independent PaymentIntent verification: %v", err)
	}
	charge, err := api.RetrieveCapturedCharge(ctx, p.ProviderID)
	chargeID = charge.ID
	if err != nil || charge.CapturedMinor != 1500 || charge.RefundedMinor != 0 || charge.Currency != "usd" {
		t.Fatalf("independent charge verification: %v", err)
	}
	waitSandboxEvidence(t, ctx, "single-use settlement", func() bool {
		var exact bool
		r := database.WithContext(ctx).Raw(`SELECT
			(SELECT count(*) FROM single_use_capture_consumption c
			 JOIN provider_events e ON e.id=c.provider_event_id JOIN inbox i ON i.provider_event_id=e.id
			 WHERE c.intent_id=? AND c.purchase_id=? AND c.payment_id=? AND c.charge_id=?
			 AND e.stripe_account_id=c.stripe_account_id AND e.verified_signature
			 AND e.stripe_account_id=? AND c.amount_minor=1500 AND c.currency='usd'
			 AND e.event_type='payment_intent.succeeded' AND i.processing_state='processed')=1
			AND (SELECT count(*) FROM payment_attempts)=1
			AND (SELECT count(*) FROM ledger_entries WHERE entry_type='capture' AND purchase_id=? AND amount_minor=1500)=1
			AND (SELECT count(*) FROM local_entitlements WHERE purchase_id=?)=1
			AND (SELECT count(*) FROM single_use_capture_consumption)=1
			AND NOT EXISTS (SELECT 1 FROM approved_payment_dispatches WHERE purchase_id=?)
			AND NOT EXISTS (SELECT 1 FROM payment_dispatch_expiry_journal WHERE purchase_id=?)
			AND (SELECT count(*) FROM payment_requests)=1`, intent, winner.PurchaseID, p.ProviderID, charge.ID, account, winner.PurchaseID, winner.PurchaseID, loser, loser).Scan(&exact)
		return r.Error == nil && exact
	})
	verifiedSettlement = true
	waitSandboxEvidence(t, ctx, "unique Stripe checkout marker", func() bool {
		found, exists, err := api.FindPaymentByRequestKey(ctx, winner.RequestKey)
		if err != nil {
			t.Fatalf("independent Stripe object search: %v", err)
		}
		return exists && found.ProviderID == p.ProviderID
	})
	verifiedProviderIdentity = true
	if posts := recorder.snapshot(); len(posts) != 3 {
		t.Fatalf("expected exactly three Stripe POSTs across all phases, observed %d", len(posts))
	}
	t.Logf("approval=%s winner=%s loser=%s payment=%s charge=%s", intent, winner.PurchaseID, loser, p.ProviderID, charge.ID)
}
