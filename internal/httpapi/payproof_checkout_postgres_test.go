package httpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	"intentguard.ai/internal/effecthttp"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/reconcile"
)

type payProofTestTransport func(*http.Request) (*http.Response, error)

func (transport payProofTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestPayProofGuardedCheckoutPostgres(t *testing.T) {
	pool := sessionTestDatabase(t)
	gormDB, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	database := &db.DB{DB: gormDB}
	scope, controller, reviewer, agentID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	controllerToken := sessionTestPrincipal(t, pool, scope, controller, auth.Controller)
	sessionTestPrincipal(t, pool, scope, reviewer, auth.Approver)
	sessionTestExec(t, pool, `INSERT INTO at_agents(scope_id,id,controller_id) VALUES ($1,$2,$3)`, scope, agentID, controller)
	sessionTestExec(t, pool, `INSERT INTO trusted_merchants(merchant_id,stripe_account_id) VALUES ('seller','acct_original')`)
	sessionTestExec(t, pool, `INSERT INTO at_catalog_merchants(scope_id,merchant_id,stripe_account_id,currency,fees_minor)
		VALUES ($1,'seller','acct_original','usd',100)`, scope)
	sessionTestExec(t, pool, `INSERT INTO at_catalog_prices(scope_id,merchant_id,item_id,unit_price_minor)
		VALUES ($1,'seller','api',1200)`, scope)

	p := auth.Principal{Scope: scope, ID: controller, Role: auth.Controller}
	human := auth.Principal{Scope: scope, ID: reviewer, Role: auth.Approver}
	sessions := agent.Sessions{DB: pool}
	intents := agent.Intents{DB: pool}
	approvals := agent.Approvals{DB: pool}
	payments := agent.Payments{DB: pool}
	ctx := context.Background()
	approved := func(key string) (agent.IntentSnapshot, agent.Approval) {
		t.Helper()
		session, _, err := sessions.Start(ctx, p, agentID, key)
		if err != nil {
			t.Fatal(err)
		}
		intent, _, err := intents.Create(ctx, p, agent.IntentRequest{
			SessionID: session.ID, MerchantID: "seller", MaxTotalMinor: 3000,
			Lines: []agent.RequestedLine{{ItemID: "api", Quantity: 2}},
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		approval, _, err := approvals.Grant(ctx, human, intent.ID, intent.Digest, key)
		if err != nil {
			t.Fatal(err)
		}
		return intent, approval
	}
	reserve := func(key string) agent.PaymentDecision {
		t.Helper()
		intent, approval := approved(key)
		decision, err := payments.Authorize(ctx, p, agent.PaymentProposal{
			IntentID: intent.ID, SessionID: intent.SessionID, ApprovalID: &approval.ID, LogicalPurchaseID: uuid.New(),
			MerchantID: intent.MerchantID, CartDigest: intent.Digest, AmountMinor: intent.AmountMinor, Currency: intent.Currency,
		}, key)
		if err != nil || decision.GrantID == nil {
			t.Fatalf("reservation: %+v %v", decision, err)
		}
		return decision
	}
	var deniedExecutionCalls int
	toolLoop := agent.ToolLoop{DB: pool, Checkout: func(context.Context, auth.Principal, uuid.UUID, string) (string, error) {
		deniedExecutionCalls++
		return "", errors.New("unexpected grant")
	}}
	for scenario, status := range map[string]string{"price": "deny", "seller": "deny", "currency": "deny", "prompt": "invalid_arguments", "quantity": "invalid_arguments"} {
		intent, approval := approved("tools-" + scenario)
		fixture, err := agent.NewToolFixture(scenario)
		if err != nil {
			t.Fatal(err)
		}
		run, err := toolLoop.Run(ctx, p, intent.ID, approval.ID, uuid.New(), fixture)
		if err != nil || len(run.Results) != 2 || run.Results[0].Status != status || run.Results[1].Status != "grant_required" || deniedExecutionCalls != 0 {
			t.Fatalf("denied %s tool loop: %+v err=%v calls=%d", scenario, run, err, deniedExecutionCalls)
		}
		audit, err := toolLoop.Audit(ctx, p, intent.SessionID)
		if err != nil || len(audit) != 4 || audit[1].Status != status || audit[1].Origin != "local_fixture" {
			t.Fatalf("invalid %s tool audit: %+v %v", scenario, audit, err)
		}
	}
	intent, approval := approved("checkout")
	fixture, err := agent.NewToolFixture("approved")
	if err != nil {
		t.Fatal(err)
	}
	localTools := agent.ToolLoop{DB: pool}
	admitted, err := localTools.Run(ctx, p, intent.ID, approval.ID, uuid.New(), fixture)
	if err != nil || len(admitted.Results) != 2 || admitted.Results[0].Status != "allow" || admitted.Results[1].Status != "execution_disabled" {
		t.Fatalf("admission from model: %+v %v", admitted, err)
	}
	audit, err := localTools.Audit(ctx, p, intent.SessionID)
	if err != nil || len(audit) != 4 || audit[1].Reference == nil {
		t.Fatalf("missing authorization reference: %+v %v", audit, err)
	}
	auditor := auth.Principal{Scope: scope, ID: uuid.New(), Role: auth.Auditor}
	sessionTestPrincipal(t, pool, scope, auditor.ID, auth.Auditor)
	evidence, err := agent.ExportAudit(ctx, pool, auditor, intent.SessionID)
	if err != nil || len(evidence.Events) != 1 || len(evidence.Tools) != 4 {
		t.Fatalf("invalid auditor export: %v", err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := agent.SealAudit(evidence, private, time.Now())
	if err != nil || agent.VerifyAudit(evidence, anchor, public) != nil {
		t.Fatalf("could not verify checkpoint against PostgreSQL export: %v", err)
	}
	if _, err := agent.ExportAudit(ctx, pool, p, intent.SessionID); !errors.Is(err, agent.ErrForbidden) {
		t.Fatalf("controller exported auditor evidence: %v", err)
	}
	outsiderAudit := auth.Principal{Scope: uuid.New(), ID: uuid.New(), Role: auth.Auditor}
	sessionTestPrincipal(t, pool, outsiderAudit.Scope, outsiderAudit.ID, auth.Auditor)
	if _, err := agent.ExportAudit(ctx, pool, outsiderAudit, intent.SessionID); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("foreign auditor saw checkout evidence: %v", err)
	}
	grant, err := payments.Get(ctx, p, *audit[1].Reference)
	if err != nil || grant.GrantID == nil {
		t.Fatalf("tool authorization grant: %+v %v", grant, err)
	}
	interrupted := reserve("interrupted")
	if _, err := database.PreparePayProofCheckout(ctx, scope, uuid.New(), *grant.GrantID); !errors.Is(err, db.ErrPayProofGrant) {
		t.Fatalf("different controller prepared grant: %v", err)
	}
	checkout, err := database.PreparePayProofCheckout(ctx, scope, controller, *grant.GrantID)
	if err != nil || checkout.PurchaseID == uuid.Nil || checkout.LogicalPurchaseID != *grant.LogicalPurchaseID {
		t.Fatalf("prepare: %+v %v", checkout, err)
	}
	retry, err := database.PreparePayProofCheckout(ctx, scope, controller, *grant.GrantID)
	if err != nil || retry != checkout {
		t.Fatalf("prepare retry changed purchase: %+v %v", retry, err)
	}
	client, err := stripe.NewSandboxProvider("sk_test_fixture", "whsec_fixture")
	if err != nil {
		t.Fatal(err)
	}
	var calls, posts atomic.Int64
	const objectID = "pi_payproofFixture"
	const chargeID = "ch_payproofFixture"
	status := "requires_payment_method"
	var captured int64
	var confirmations, captures int
	var marker string
	reply := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	paymentBody := func(expand bool) string {
		charge := `null`
		if expand {
			charge = fmt.Sprintf(`{"id":%q,"livemode":false,"payment_intent":%q,"currency":"usd","captured":false,
				"payment_method_details":{"type":"card","card":{"capture_before":%d}}}`, chargeID, objectID, time.Now().Add(time.Hour).Unix())
		} else if status != "requires_payment_method" {
			charge = fmt.Sprintf("%q", chargeID)
		}
		return fmt.Sprintf(`{"id":%q,"status":%q,"amount":2500,"amount_received":%d,"amount_capturable":2500,"currency":"usd",
			"capture_method":"manual","created":1700000000,"livemode":false,"latest_charge":%s,"metadata":{"intentguard_request":%q}}`,
			objectID, status, captured, charge, marker)
	}
	api := stripe.SandboxCheckout{SandboxProvider: client.WithTransport(func(http.RoundTripper) http.RoundTripper {
		return payProofTestTransport(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v1/account":
				return reply(`{"object":"account","id":"acct_original"}`)
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
				posts.Add(1)
				if err := r.ParseForm(); err != nil {
					return nil, err
				}
				marker = r.PostForm.Get("metadata[intentguard_request]")
				if r.PostForm.Get("amount") != "2500" || r.PostForm.Get("currency") != "usd" ||
					r.PostForm.Get("capture_method") != "manual" || marker == "" ||
					!strings.HasPrefix(r.Header.Get("Idempotency-Key"), "payproof-checkout-") {
					return nil, errors.New("unexpected provider checkout parameters")
				}
				return reply(paymentBody(false))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_intents/"+objectID:
				return reply(paymentBody(r.URL.Query().Get("expand[]") == "latest_charge"))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/"+objectID+"/confirm":
				if err := r.ParseForm(); err != nil || r.PostForm.Get("payment_method") != "pm_card_visa" || r.Header.Get("Idempotency-Key") == "" {
					return nil, errors.New("unexpected confirmation parameters")
				}
				confirmations++
				status = "requires_capture"
				return reply(paymentBody(false))
			case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents/"+objectID+"/capture":
				if err := r.ParseForm(); err != nil || r.PostForm.Get("amount_to_capture") != "2500" || r.Header.Get("Idempotency-Key") == "" {
					return nil, errors.New("unexpected capture parameters")
				}
				captures++
				status, captured = "succeeded", 2500
				return reply(paymentBody(false))
			default:
				return nil, fmt.Errorf("unexpected provider transport %s %s", r.Method, r.URL.Path)
			}
		})
	})}
	if _, err := database.RequestApprovedPayment(ctx, api, checkout.PurchaseID.String()); !errors.Is(err, db.ErrPayProofGrant) || calls.Load() != 0 {
		t.Fatalf("legacy checkout bypass: %v calls=%d", err, calls.Load())
	}
	if _, err := database.RequestPayment(ctx, api, provider.CreatePaymentRequest{
		IntentID: checkout.PurchaseID.String(), AmountMinor: 2500, Currency: "usd", IdempotencyKey: "alternative",
	}); !errors.Is(err, db.ErrPayProofGrant) || calls.Load() != 0 {
		t.Fatalf("generic checkout bypass: %v calls=%d", err, calls.Load())
	}
	for range 2 {
		snapshot, err := database.RequestPayProofCheckout(ctx, api, scope, controller, *grant.GrantID)
		if err != nil || snapshot.ProviderID != objectID || snapshot.CapturedMinor != 0 || posts.Load() != 1 {
			t.Fatalf("guarded creation or replay: %+v posts=%d err=%v", snapshot, posts.Load(), err)
		}
	}
	before := calls.Load()
	for _, operation := range []string{"confirm", "capture"} {
		amount := int64(0)
		if operation == "capture" {
			amount = 2500
		}
		if _, err := database.DispatchApprovedPayment(ctx, api, checkout.PurchaseID.String(), operation, amount); !errors.Is(err, db.ErrPayProofGrant) || calls.Load() != before {
			t.Fatalf("legacy %s bypass: %v calls=%d", operation, err, calls.Load())
		}
	}

	revokingAPI := stripe.SandboxCheckout{SandboxProvider: client.WithTransport(func(http.RoundTripper) http.RoundTripper {
		return payProofTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/account" {
				posts.Add(1)
				return nil, errors.New("unexpected request after revocation")
			}
			if _, err := approvals.Revoke(ctx, human, interrupted.IntentID, *interrupted.ApprovalID); err != nil {
				return nil, err
			}
			return reply(`{"object":"account","id":"acct_original"}`)
		})
	})}
	if _, err := database.RequestPayProofCheckout(ctx, revokingAPI, scope, controller, *interrupted.GrantID); err == nil || posts.Load() != 1 {
		t.Fatalf("revocation between account lookup and wire gate: posts=%d err=%v", posts.Load(), err)
	}
	before = calls.Load()
	if _, err := database.DispatchPayProofPayment(ctx, api, scope, uuid.New(), *grant.GrantID, "confirm"); !errors.Is(err, db.ErrPayProofGrant) || calls.Load() != before {
		t.Fatalf("foreign controller reached transport: calls=%d err=%v", calls.Load(), err)
	}
	if err := database.SetInitialInventory(ctx, "seller", "api", 5); err != nil {
		t.Fatal(err)
	}
	if err := database.EnableExternalFulfillment(ctx, checkout.PurchaseID.String()); err != nil {
		t.Fatal(err)
	}
	executionAPI := configuredHandler(pool, func(ctx context.Context, principal auth.Principal, grantID uuid.UUID, operation string) (provider.PaymentSnapshot, error) {
		return database.DispatchPayProofPayment(ctx, api, principal.Scope, principal.ID, grantID, operation)
	})
	for _, trial := range []struct{ operation, status string }{{"confirm", "requires_capture"}, {"capture", "succeeded"}} {
		for range 2 {
			raw := fmt.Sprintf(`{"grant_id":%q,"operation":%q}`, grant.GrantID.String(), trial.operation)
			request := httptest.NewRequest(http.MethodPost, "/v1/payments/execute", strings.NewReader(raw))
			request.Header.Set("Authorization", "Bearer "+controllerToken)
			request.Header.Set("X-Idempotency-Key", trial.operation)
			response := httptest.NewRecorder()
			executionAPI.ServeHTTP(response, request)
			var payment provider.PaymentSnapshot
			if response.Code != http.StatusOK || json.NewDecoder(response.Body).Decode(&payment) != nil || payment.Status != trial.status || payment.ProviderID != objectID {
				t.Fatalf("%s: HTTP %d %+v %s", trial.operation, response.Code, payment, response.Body.String())
			}
		}
	}
	if confirmations != 1 || captures != 1 {
		t.Fatalf("unexpected transport mutation counts: confirm=%d capture=%d", confirmations, captures)
	}
	if _, err := approvals.Revoke(ctx, human, grant.IntentID, *grant.ApprovalID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.RequestPayProofCheckout(ctx, api, scope, controller, *grant.GrantID); !errors.Is(err, db.ErrPayProofGrant) {
		t.Fatalf("revoked grant allowed a new checkout: %v", err)
	}
	before = calls.Load()
	if _, err := database.DispatchPayProofPayment(ctx, api, scope, controller, *grant.GrantID, "capture"); !errors.Is(err, db.ErrPayProofGrant) || calls.Load() != before {
		t.Fatalf("revoked dispatch reached transport: calls=%d err=%v", calls.Load(), err)
	}
	if snapshot, err := database.ReconcileApprovedCheckout(ctx, api, checkout.PurchaseID.String()); err != nil || snapshot.ProviderID != objectID || posts.Load() != 1 {
		t.Fatalf("read-only recovery after revocation: %+v posts=%d err=%v", snapshot, posts.Load(), err)
	}
	local, err := database.PayProofCheckoutState(ctx, scope, controller, *grant.GrantID)
	if err != nil || local.State != "provider_object_recorded" || local.CapturedMinor != 0 {
		t.Fatalf("provider response is not committed capture evidence: %+v %v", local, err)
	}
	now := time.Now().Unix()
	raw := []byte(fmt.Sprintf(`{"id":"evt_payproofFixture","object":"event","created":%d,"livemode":false,"account":"acct_original",
		"type":"payment_intent.succeeded","data":{"object":{"id":%q,"object":"payment_intent","livemode":false,
		"status":"succeeded","amount":2500,"amount_received":2500,"currency":"usd","latest_charge":%q}}}`, now, objectID, chargeID))
	mac := hmac.New(sha256.New, []byte("whsec_fixture"))
	fmt.Fprintf(mac, "%d.", now)
	mac.Write(raw)
	event, err := client.VerifyAndDecodeWebhook(raw, fmt.Sprintf("t=%d,v1=%x", now, mac.Sum(nil)))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := database.AcceptStripeEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if processed, err := database.ProcessStripeInbox(ctx); err != nil || !processed {
		t.Fatalf("capture inbox: processed=%v err=%v", processed, err)
	}
	if processed, err := database.ProcessStripeInbox(ctx); err != nil || processed {
		t.Fatalf("duplicate capture had pending work: processed=%v err=%v", processed, err)
	}
	local, err = database.PayProofCheckoutState(ctx, scope, controller, *grant.GrantID)
	if err != nil || local.State != "capture_recorded" || local.CapturedMinor != 2500 {
		t.Fatalf("missing committed capture: %+v %v", local, err)
	}
	if _, err := pool.ExecContext(ctx, `DELETE FROM ledger_entries WHERE purchase_id=$1`, checkout.PurchaseID); err == nil {
		t.Fatal("scoped ledger posting was mutable")
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/dashboard/intents/"+grant.IntentID.String()+"/timeline", nil)
	request.Header.Set("Authorization", "Bearer "+controllerToken)
	response := httptest.NewRecorder()
	handler(pool).ServeHTTP(response, request)
	var timeline struct{ Events []dashboardEvent }
	if err := json.NewDecoder(response.Body).Decode(&timeline); err != nil || response.Code != http.StatusOK {
		t.Fatalf("timeline HTTP status %d: %v", response.Code, err)
	}
	seen := make(map[string]bool)
	for _, event := range timeline.Events {
		seen[event.Kind] = true
	}
	for _, kind := range []string{"decision.allow", "checkout.creation_claimed", "dispatch.confirm.provider_confirmed", "capture.recorded", "entitlement.granted", "approval.revoked"} {
		if !seen[kind] {
			t.Errorf("checkout timeline missing %s: %+v", kind, timeline.Events)
		}
	}
	site := handler(pool)
	call := func(method, path, token, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Idempotency-Key", key)
		w := httptest.NewRecorder()
		site.ServeHTTP(w, r)
		return w
	}
	body := fmt.Sprintf(`{"purchase_id":%q}`, checkout.PurchaseID.String())
	readRun := func(response *httptest.ResponseRecorder, status int) reconciliationRun {
		t.Helper()
		var run reconciliationRun
		if response.Code != status || json.NewDecoder(response.Body).Decode(&run) != nil || run.Report == nil {
			t.Fatalf("reconciliation response %d: %s", response.Code, response.Body.String())
		}
		return run
	}
	unobserved := readRun(call(http.MethodPost, "/v1/reconciliations", controllerToken, "before-destination", body), http.StatusCreated)
	if unobserved.Report.Confirmed != 2500 || unobserved.Report.Ledgered != 2500 || unobserved.Report.Findings[3].Status != reconcile.StatusNeedsReview {
		t.Fatalf("missing independent evidence should be unresolved: %+v", unobserved.Report)
	}
	destinationDB, err := gorm.Open(postgres.New(postgres.Config{Conn: sessionTestDatabase(t)}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	destination := effecthttp.FulfillmentStore{DB: destinationDB, GrantAuthorized: database.ExternalGrantAuthorized}
	if err := destination.Init(ctx); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(effecthttp.FulfillmentHandler(destination, "local-test-token"))
	t.Cleanup(server.Close)
	adapter, err := effecthttp.NewFulfillmentClient(server.URL, "local-test-token")
	if err != nil {
		t.Fatal(err)
	}
	if worked, err := database.ProcessExternalFulfillment(ctx, adapter); err != nil || !worked {
		t.Fatalf("reference destination: worked=%v err=%v", worked, err)
	}
	remote, err := adapter.Observe(ctx, "fulfillment:grant:"+checkout.PurchaseID.String(), checkout.PurchaseID.String(), "grant")
	if err != nil || !remote.Applied || !remote.Active {
		t.Fatalf("destination readback: %+v %v", remote, err)
	}
	matched := readRun(call(http.MethodPost, "/v1/reconciliation-runs", controllerToken, "after-destination", body), http.StatusCreated)
	if matched.Report.Delivered != 1 || matched.Report.Findings[3].Status != reconcile.StatusMatched || len(matched.Provenance) != 4 {
		t.Fatalf("expected four correlated planes: %+v", matched)
	}
	repeat := readRun(call(http.MethodPost, "/v1/reconciliations", controllerToken, "before-destination", body), http.StatusOK)
	if repeat.ID != unobserved.ID || repeat.Report.Delivered != 0 {
		t.Fatal("replaying a run must preserve the original observation")
	}
	if got := call(http.MethodGet, "/v1/findings/"+matched.FindingIDs["REC-04"], controllerToken, "", ""); got.Code != http.StatusOK {
		t.Fatalf("read finding: %d", got.Code)
	}
	outsider := sessionTestPrincipal(t, pool, uuid.New(), uuid.New(), auth.Controller)
	if got := call(http.MethodGet, "/v1/reconciliations/"+matched.ID.String(), outsider, "", ""); got.Code != http.StatusNotFound {
		t.Fatalf("cross-scope run visibility: %d", got.Code)
	}
	biller := sessionTestPrincipal(t, pool, scope, uuid.New(), auth.BillingObserver)
	meter := sessionTestPrincipal(t, pool, scope, uuid.New(), auth.DeliveryObserver)
	service := uuid.NewString()
	usagePath := "/v1/purchases/" + checkout.PurchaseID.String() + "/usage-observations"
	billed := fmt.Sprintf(`{"service_request_id":%q,"units":2}`, service)
	metered := fmt.Sprintf(`{"service_request_id":%q,"units":1}`, service)
	for _, test := range []struct {
		token, body string
		status      int
	}{
		{controllerToken, billed, http.StatusForbidden}, {biller, billed, http.StatusCreated},
		{biller, billed, http.StatusOK}, {biller, metered, http.StatusConflict}, {meter, metered, http.StatusCreated},
	} {
		if got := call(http.MethodPost, usagePath, test.token, "", test.body); got.Code != test.status {
			t.Fatalf("usage observation: status %d, expected %d: %s", got.Code, test.status, got.Body.String())
		}
	}
	usage := readRun(call(http.MethodPost, "/v1/reconciliations", controllerToken, "usage", body), http.StatusCreated)
	if usage.Report.Findings[6].Status != reconcile.StatusMismatch {
		t.Fatalf("expected independently observed usage mismatch: %+v", usage.Report.Findings[6])
	}
	verification := call(http.MethodPost, "/v1/verification-runs", controllerToken, "fault", `{"scenario":"fault","seed":42,"max_schedules":500}`)
	var run verificationRun
	if verification.Code != http.StatusCreated || json.NewDecoder(verification.Body).Decode(&run) != nil || run.Result.Witness == nil || len(run.Result.Witness.Steps) != 2 {
		t.Fatalf("stored verification run: status %d", verification.Code)
	}
	if got := call(http.MethodGet, "/v1/verification-runs/"+run.ID.String(), outsider, "", ""); got.Code != http.StatusNotFound {
		t.Fatalf("cross-scope verification run visibility: %d", got.Code)
	}
	if got := call(http.MethodPost, "/v1/verification-runs", controllerToken, "fault", `{"scenario":"control","seed":42,"max_schedules":500}`); got.Code != http.StatusConflict {
		t.Fatalf("changed verification request key: %d", got.Code)
	}
}
