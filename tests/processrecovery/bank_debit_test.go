package processrecovery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/effecthttp"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/trace"
)

func testAutomaticDebitFailure(t *testing.T, ctx context.Context, database *db.DB, operator, worker, compensation, secret string, baseEnv []string, currency, rail, method string) {
	t.Helper()
	merchant := "debit-fixture-" + currency
	account := "acct_DebitFixture" + currency
	const item = "reversible-unit"
	payment := "pi_automatic_debit_fixture_" + currency
	if err := database.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	if err := database.SetInitialInventory(ctx, merchant, item, 1); err != nil {
		t.Fatal(err)
	}
	intent, purchase, key := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, entry := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
		VALUES (?,'fixture',?,?,1500,?,'APPROVED',now()+interval '1 hour')`, []any{intent, merchant, currency, []byte(purchase)}},
		{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'debit-case','pending')`, []any{purchase, intent}},
		{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,?,1)`, []any{intent, item}},
	} {
		if err := database.Exec(entry.query, entry.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.ApproveQuote(ctx, db.QuoteApproval{PurchaseID: purchase, ItemID: item, Quantity: 1, RequestKey: key,
		UnitPriceMinor: 1500, ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var creates, confirms, captures atomic.Int64
	var failed atomic.Bool
	testProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := "requires_payment_method"
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/account":
			fmt.Fprintf(w, `{"object":"account","id":%q}`, account)
			return
		case "POST /v1/payment_intents":
			creates.Add(1)
			if r.ParseForm() != nil || r.Header.Get("Idempotency-Key") != key || r.PostForm.Get("amount") != "1500" ||
				r.PostForm.Get("currency") != currency || r.PostForm.Get("capture_method") != "automatic" || r.PostForm.Get("payment_method_types[]") != rail {
				t.Error("unexpected automatic debit checkout wire request")
				w.WriteHeader(400)
				return
			}
		case "POST /v1/payment_intents/" + payment + "/confirm":
			confirms.Add(1)
			if r.ParseForm() != nil || r.Header.Get("Idempotency-Key") != "intentguard-confirm-"+purchase ||
				r.PostForm.Get("payment_method") != method || r.PostForm.Get("mandate_data[customer_acceptance][type]") != "online" ||
				r.PostForm.Get("mandate_data[customer_acceptance][online][ip_address]") != "127.0.0.1" ||
				r.PostForm.Get("mandate_data[customer_acceptance][online][user_agent]") != "IntentGuard-LCY09-Sandbox/1" {
				t.Error("unexpected automatic debit confirmation wire request")
				w.WriteHeader(400)
				return
			}
			status = "processing"
		case "POST /v1/payment_intents/" + payment + "/capture":
			captures.Add(1)
			w.WriteHeader(400)
			return
		case "GET /v1/payment_intents/" + payment:
			if confirms.Load() > 0 && !failed.Load() {
				status = "processing"
			}
		default:
			w.WriteHeader(404)
			return
		}
		fmt.Fprintf(w, `{"object":"payment_intent","id":%q,"livemode":false,"status":%q,"amount":1500,"amount_received":0,"currency":%q,"capture_method":"automatic","created":%d,"metadata":{"intentguard_request":%q}}`,
			payment, status, currency, time.Now().Unix(), fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
	}))
	defer testProvider.Close()
	env := append(append([]string(nil), baseEnv...), "INTENTGUARD_TEST_STRIPE_FIXTURE_URL="+testProvider.URL,
		"STRIPE_TEST_SECRET_KEY=sk_test_local_fixture", "INTENTGUARD_TEST_LEGACY_FIXTURES=0")
	token := uuid.NewString()
	startDestination := func() (*child, string) {
		t.Helper()
		service := startChild(t, ctx, compensation, append(baseEnv, "INTENTGUARD_REFERENCE_EFFECT_TOKEN="+token, "INTENTGUARD_REFERENCE_EFFECT_PORT=0")...)
		return service, "http://" + expectLine(t, ctx, service, "reference compensation listening on ")
	}
	destination, address := startDestination()
	startCompensator := func(boundary string) *child {
		t.Helper()
		return startChild(t, ctx, worker, append(env, "INTENTGUARD_REFERENCE_EFFECT_URL="+address, "INTENTGUARD_REFERENCE_EFFECT_TOKEN="+token,
			"INTENTGUARD_TEST_COMPENSATION_BARRIER="+boundary)...)
	}
	checkDestination := func() {
		t.Helper()
		client, err := effecthttp.NewClient(address, token)
		if err != nil {
			t.Fatal(err)
		}
		if applied, err := client.Applied(ctx, "reverse-entitlement:"+purchase, purchase); err != nil || !applied {
			t.Fatalf("independent destination reversal not visible: %t %v", applied, err)
		}
	}
	invoke := func(want bool, args ...string) {
		t.Helper()
		process := startChildWithArgs(t, ctx, operator, args, env...)
		if err := <-process.done; (err == nil) != want {
			var lines []string
			for line := range process.lines {
				lines = append(lines, line)
			}
			t.Fatalf("command %v success=%t output=%v error=%v", args, want, lines, err)
		}
	}
	invoke(true, "operator", "enable-sandbox-bank-debit", "--purchase", purchase)
	invoke(true, "sandbox-checkout", "--purchase", purchase)
	invoke(false, "operator", "enable-sandbox-bank-debit", "--purchase", purchase)
	invoke(false, "sandbox-payment", "capture", "--purchase", purchase, "--amount", "1500")
	invoke(true, "sandbox-payment", "confirm", "--purchase", purchase)
	invoke(false, "operator", "grant-reference-provisional", "--purchase", purchase)
	verifier, err := stripe.NewWebhookVerifier(secret, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	accept := func(id, kind, status string) {
		t.Helper()
		now := time.Now().Unix()
		raw := []byte(fmt.Sprintf(`{"id":%q,"object":"event","account":%q,"type":%q,"livemode":false,"created":%d,"data":{"object":{"id":%q,"object":"payment_intent","status":%q,"amount":1500,"amount_received":0,"currency":%q}}}`, id+"_"+currency, account, kind, now, payment, status, currency))
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "%d.", now)
		mac.Write(raw)
		event, err := verifier.VerifyAndDecodeWebhook(raw, fmt.Sprintf("t=%d,v1=%x", now, mac.Sum(nil)))
		if err != nil {
			t.Fatal(err)
		}
		if err := database.AcceptStripeEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	accept("evt_sandbox_debit_processing", "payment_intent.processing", "processing")
	if ok, err := database.ProcessStripeInbox(ctx); err != nil || !ok {
		t.Fatalf("process authenticated fixture: %t %v", ok, err)
	}
	accept("evt_sandbox_debit_stale_failure", "payment_intent.payment_failed", "requires_payment_method")
	invoke(false, "operator", "grant-reference-provisional", "--purchase", purchase)
	classifying := startChild(t, ctx, worker, append(env, "INTENTGUARD_TEST_BARRIER=after_commit")...)
	expectLine(t, ctx, classifying, "barrier:after_commit")
	killAtBarrier(t, classifying, "stale_debit_failure_before_provisional_grant")
	var classification string
	if err := database.Raw(`SELECT i.processing_state FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
		WHERE e.provider_event_id=?`, "evt_sandbox_debit_stale_failure_"+currency).Scan(&classification).Error; err != nil || classification != "ignored" {
		t.Fatalf("stale debit failure changed the grant prerequisites: %s %v", classification, err)
	}
	for range 2 {
		invoke(true, "operator", "grant-reference-provisional", "--purchase", purchase)
	}
	ref := db.ReferenceCompensation{Database: database}
	if active, err := ref.ProvisionalAccess(ctx, purchase); err != nil || !active {
		t.Fatalf("verifiable provisional access: %t %v", active, err)
	}
	failed.Store(true)
	accept("evt_sandbox_debit_failure", "payment_intent.payment_failed", "requires_payment_method")
	if active, err := ref.ProvisionalAccess(ctx, purchase); err != nil || active {
		t.Fatalf("pending failure still allows access: %t %v", active, err)
	}
	before := startChild(t, ctx, worker, append(env, "INTENTGUARD_TEST_BARRIER=before_commit")...)
	expectLine(t, ctx, before, "barrier:before_commit")
	killAtBarrier(t, before, "automatic_debit_failure_before_commit")
	beforeCompensation := startCompensator("before_compensation_commit")
	expectLine(t, ctx, beforeCompensation, "barrier:before_compensation_commit")
	checkDestination()
	killAtBarrier(t, beforeCompensation, "automatic_debit_before_compensation_commit")
	killAtBarrier(t, destination, "automatic_debit_after_destination_commit")
	destination, address = startDestination()
	checkDestination()
	resumed := startCompensator("after_compensation_commit")
	expectLine(t, ctx, resumed, "barrier:after_compensation_commit")
	killAtBarrier(t, resumed, "automatic_debit_compensation_after_commit")
	killAtBarrier(t, destination, "automatic_debit_destination_shutdown")
	var seen struct {
		State, Reservation                             string
		Ledger, Receipts, Reversals, Grants, Available int64
	}
	if err := database.Raw(`SELECT p.state,r.status AS reservation,
		(SELECT count(*) FROM ledger_entries WHERE purchase_id=p.id) AS ledger,
		(SELECT count(*) FROM business_effects WHERE purchase_id=p.id) AS receipts,
		(SELECT count(*) FROM reference_compensation_inbox WHERE purchase_id=p.id) AS reversals,
		(SELECT count(*) FROM provisional_grant_authorizations WHERE purchase_id=p.id AND safe_mode='operator_sandbox_debit_processing') AS grants,
		(SELECT available FROM sandbox_inventory WHERE merchant_id=? AND item_id=?) AS available
		FROM purchases p JOIN inventory_reservations r ON r.purchase_id=p.id WHERE p.id=?`, merchant, item, purchase).Scan(&seen).Error; err != nil || seen.State != "payment_failed" || seen.Reservation != "released" || seen.Ledger != 0 || seen.Receipts != 0 || seen.Reversals != 1 || seen.Grants != 1 || seen.Available != 1 ||
		creates.Load() != 1 || confirms.Load() != 1 || captures.Load() != 0 {
		t.Fatalf("automatic debit effects: %+v create=%d confirm=%d capture=%d err=%v", seen, creates.Load(), confirms.Load(), captures.Load(), err)
	}
	for _, audit := range []struct {
		read  func(context.Context, string) ([]trace.Event, error)
		check invariants.Invariant
	}{
		{database.ProvisionalGrantTrace, invariants.NewLCY02()}, {database.CompensationTrace, invariants.NewLCY09()},
	} {
		events, err := audit.read(ctx, purchase)
		if err != nil || len(events) == 0 || trace.VerifyChain(events) != nil || len(audit.check.Check(events, invariants.CheckContext{})) != 0 {
			t.Fatalf("%s audit failed: %v", audit.check.ID(), err)
		}
	}
}
