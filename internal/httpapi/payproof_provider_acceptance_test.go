package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

// This optional test creates and refunds one bounded test-mode payment. Run in
// a disposable database. Keep its provider identifiers and output local.
func TestPayProofStripeSandboxAcceptance(t *testing.T) {
	if os.Getenv("PAYPROOF_STRIPE_SANDBOX_ACCEPTANCE") != "1" {
		t.Skip("requires explicit Stripe test-mode acceptance opt-in")
	}
	if os.Getenv("INTENTGUARD_QUEUE_TEST") != "1" || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Fatal("the opted-in Stripe acceptance check requires disposable PostgreSQL")
	}
	key := os.Getenv("PAYPROOF_STRIPE_ACCEPTANCE_KEY")
	configuredSecret := os.Getenv("PAYPROOF_STRIPE_ACCEPTANCE_WEBHOOK_SECRET")
	stripeClient, err := stripe.NewSandboxProvider(key, configuredSecret)
	if err != nil || !strings.HasPrefix(key, "sk_test_") {
		t.Fatal("configure valid Stripe test-mode credentials")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	sandbox := stripe.SandboxCheckout{SandboxProvider: stripeClient}
	account, err := sandbox.AuthenticatedAccount(ctx)
	if err != nil {
		t.Fatalf("sandbox account authentication failed: %v", err)
	}
	pool := sessionTestDatabase(t)
	gormDB, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	database := &db.DB{DB: gormDB}
	var verifier atomic.Pointer[stripe.WebhookVerifier]
	var paymentID atomic.Value
	paymentID.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := verifier.Load()
		if v == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		event, err := v.VerifyAndDecodeWebhook(body, r.Header.Get("Stripe-Signature"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if expected := paymentID.Load().(string); expected != "" && event.PaymentID == expected {
			if err := database.AcceptStripeEvent(r.Context(), event); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	listenCtx, stop := context.WithCancel(ctx)
	defer stop()
	secret := startStripeAcceptanceListener(t, listenCtx, key, server.URL)
	signed, err := stripe.NewWebhookVerifier(secret, 5*time.Minute)
	if err != nil {
		t.Fatal("Stripe CLI did not establish a verifier")
	}
	signed, err = signed.WithDirectAccount(account)
	if err != nil {
		t.Fatal("Stripe CLI did not establish a direct-account verifier")
	}
	verifier.Store(signed)
	amount := int64(2500)
	available := os.Getenv("PAYPROOF_STRIPE_AVAILABLE_BALANCE") == "1"
	if available {
		amount = 1500 // The owner-only sandbox fixture is capped at $15.
	}
	scope, controller, reviewer, agentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	sessionTestPrincipal(t, pool, scope, controller, auth.Controller)
	sessionTestPrincipal(t, pool, scope, reviewer, auth.Approver)
	sessionTestExec(t, pool, `INSERT INTO at_agents(scope_id,id,controller_id) VALUES ($1,$2,$3)`, scope, agentID, controller)
	sessionTestExec(t, pool, `INSERT INTO trusted_merchants(merchant_id,stripe_account_id) VALUES ('seller',$1)`, account)
	sessionTestExec(t, pool, `INSERT INTO at_catalog_merchants(scope_id,merchant_id,stripe_account_id,currency) VALUES ($1,'seller',$2,'usd')`, scope, account)
	sessionTestExec(t, pool, `INSERT INTO at_catalog_prices(scope_id,merchant_id,item_id,unit_price_minor) VALUES ($1,'seller','api',$2)`, scope, amount)
	p := auth.Principal{Scope: scope, ID: controller, Role: auth.Controller}
	human := auth.Principal{Scope: scope, ID: reviewer, Role: auth.Approver}
	session, _, err := (agent.Sessions{DB: pool}).Start(ctx, p, agentID, "sandbox-acceptance")
	if err != nil {
		t.Fatal(err)
	}
	intent, _, err := (agent.Intents{DB: pool}).Create(ctx, p, agent.IntentRequest{
		SessionID: session.ID, MerchantID: "seller", MaxTotalMinor: 3000, Lines: []agent.RequestedLine{{ItemID: "api", Quantity: 1}},
	}, "sandbox-acceptance")
	if err != nil {
		t.Fatal(err)
	}
	approval, _, err := (agent.Approvals{DB: pool}).Grant(ctx, human, intent.ID, intent.Digest, "sandbox-acceptance")
	if err != nil {
		t.Fatal(err)
	}
	decision, err := (agent.Payments{DB: pool}).Authorize(ctx, p, agent.PaymentProposal{
		IntentID: intent.ID, ApprovalID: &approval.ID, SessionID: session.ID, MerchantID: intent.MerchantID,
		CartDigest: intent.Digest, Currency: "usd", AmountMinor: amount, LogicalPurchaseID: uuid.New(),
	}, "sandbox-acceptance")
	if err != nil || decision.GrantID == nil {
		t.Fatalf("scoped authorization failed: %v", err)
	}
	grant := *decision.GrantID
	checkout, err := database.PreparePayProofCheckout(ctx, scope, controller, grant)
	if err != nil {
		t.Fatal(err)
	}
	if available {
		if err := database.SelectSandboxCardFixture(ctx, checkout.PurchaseID.String(), "available_balance"); err != nil {
			t.Fatalf("select available balance card fixture: %v", err)
		}
	}
	if err := database.SetInitialInventory(ctx, "seller", "api", 1); err != nil {
		t.Fatal(err)
	}
	created, err := database.RequestPayProofCheckout(ctx, sandbox, scope, controller, grant)
	if err != nil || created.AmountMinor != amount || created.CapturedMinor != 0 {
		t.Fatalf("scoped sandbox create failed: %v", err)
	}
	t.Logf("private sandbox recovery reference: %s", created.ProviderID)
	paymentID.Store(created.ProviderID)
	for _, trial := range []struct{ operation, expected string }{{"confirm", "requires_capture"}, {"capture", "succeeded"}} {
		for range 2 {
			result, err := database.DispatchPayProofPayment(ctx, sandbox, scope, controller, grant, trial.operation)
			if err != nil || result.Status != trial.expected || result.ProviderID != created.ProviderID {
				t.Fatalf("scoped sandbox %s failed: %v", trial.operation, err)
			}
		}
	}
	awaitProviderCheckout(t, ctx, database, func() bool {
		state, err := database.PayProofCheckoutState(ctx, scope, controller, grant)
		return err == nil && state.CapturedMinor == amount && state.State == "capture_recorded"
	})
	capture, err := database.ReconcileCapturedPurchase(ctx, sandbox, checkout.PurchaseID.String())
	if err != nil || capture.Status != "matched" || capture.LocalNetMinor != amount {
		t.Fatalf("provider capture and ledger disagree: status=%s reason=%s err=%v", capture.Status, capture.Reason, err)
	}
	refund, err := sandbox.Refund(ctx, provider.RefundRequest{PaymentID: created.ProviderID, AmountMinor: amount,
		IdempotencyKey: "payproof-acceptance-refund-" + checkout.PurchaseID.String()})
	if err != nil || refund.Status != "succeeded" {
		t.Fatalf("test-mode refund failed: %v", err)
	}
	awaitProviderCheckout(t, ctx, database, func() bool {
		var net int64
		err := pool.QueryRowContext(ctx, `SELECT COALESCE(sum(amount_minor),-1) FROM ledger_entries WHERE purchase_id=$1`, checkout.PurchaseID).Scan(&net)
		return err == nil && net == 0
	})
	refunded, err := database.ReconcileCapturedPurchase(ctx, sandbox, checkout.PurchaseID.String())
	if err != nil || refunded.Status != "matched" || refunded.LocalNetMinor != 0 {
		t.Fatalf("provider refund and ledger disagree: status=%s reason=%s err=%v", refunded.Status, refunded.Reason, err)
	}
	t.Logf("Stripe test-mode capture and full refund matched signed inbox and merchant ledger; capture settlement=%s; refund settlement=%s", capture.QuiescenceStatus, refunded.QuiescenceStatus)
	if path := os.Getenv("PAYPROOF_STRIPE_ACCEPTANCE_EVIDENCE"); path != "" {
		record, err := json.MarshalIndent(map[string]any{
			"observed_at": time.Now().UTC(), "payment_id": created.ProviderID, "purchase_id": checkout.PurchaseID,
			"amount_minor": amount, "currency": "usd", "capture": capture, "refund": refunded,
		}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal("could not create acceptance evidence file")
		}
		if _, err := file.Write(record); err != nil {
			_ = file.Close()
			t.Fatal("could not write acceptance evidence")
		}
		if err := file.Close(); err != nil {
			t.Fatal("could not close acceptance evidence")
		}
	}
	if available && capture.QuiescenceStatus != "verified" {
		t.Fatalf("available-balance fixture did not verify capture settlement: %s", capture.QuiescenceReason)
	}
}

func startStripeAcceptanceListener(t *testing.T, ctx context.Context, key, target string) string {
	t.Helper()
	command := exec.CommandContext(ctx, "stripe", "listen", "--skip-update", "--color", "off", "--events-from", "@self", "--events", "payment_intent.succeeded,refund.created,refund.updated", "--forward-to", target)
	command.Env = append(os.Environ(), "STRIPE_API_KEY="+key)
	reader, writer := io.Pipe()
	command.Stdout, command.Stderr = writer, writer
	if err := command.Start(); err != nil {
		t.Fatal("could not start the Stripe CLI listener")
	}
	t.Cleanup(func() { _ = reader.Close() })
	secret := make(chan string, 1)
	done := make(chan struct{})
	go func() { _ = command.Wait(); _ = writer.Close(); close(done) }()
	go func() {
		scanner := bufio.NewScanner(reader)
		pattern := regexp.MustCompile(`whsec_[A-Za-z0-9_]+`)
		for scanner.Scan() {
			if key := pattern.FindString(scanner.Text()); key != "" {
				select {
				case secret <- key:
				default:
				}
			}
		}
	}()
	select {
	case value := <-secret:
		return value
	case <-done:
		t.Fatal("Stripe CLI stopped before establishing the listener")
	case <-time.After(30 * time.Second):
		t.Fatal("Stripe CLI did not establish the listener within 30 seconds")
	}
	return ""
}

func awaitProviderCheckout(t *testing.T, ctx context.Context, database *db.DB, match func() bool) {
	t.Helper()
	deadline := time.NewTimer(45 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	for {
		if _, err := database.ProcessStripeInbox(ctx); err != nil {
			t.Fatal(err)
		}
		if match() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-deadline.C:
			t.Fatal("matching signed Stripe evidence did not reach the ledger within 45 seconds")
		case <-poll.C:
		}
	}
}
