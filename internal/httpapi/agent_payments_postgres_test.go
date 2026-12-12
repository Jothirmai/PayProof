package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/policy"
)

func TestAgentTrustPaymentAuthorizationPostgres(t *testing.T) {
	database := sessionTestDatabase(t)
	scope, controller, approver, auditor, outsider := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	controllerToken := sessionTestPrincipal(t, database, scope, controller, auth.Controller)
	approverToken := sessionTestPrincipal(t, database, scope, approver, auth.Approver)
	auditorToken := sessionTestPrincipal(t, database, scope, auditor, auth.Auditor)
	outsiderToken := sessionTestPrincipal(t, database, uuid.New(), outsider, auth.Auditor)
	peerToken := sessionTestPrincipal(t, database, scope, uuid.New(), auth.Controller)
	agentID := uuid.New()
	sessionTestExec(t, database, `INSERT INTO at_agents(scope_id,id,controller_id) VALUES ($1,$2,$3)`, scope, agentID, controller)
	sessionTestExec(t, database, `INSERT INTO trusted_merchants(merchant_id,stripe_account_id) VALUES ('seller','acct_original')`)
	sessionTestExec(t, database, `INSERT INTO at_catalog_merchants(scope_id,merchant_id,stripe_account_id,currency)
		VALUES ($1,'seller','acct_original','usd')`, scope)
	sessionTestExec(t, database, `INSERT INTO at_catalog_prices(scope_id,merchant_id,item_id,unit_price_minor)
		VALUES ($1,'seller','api',2500)`, scope)
	p := auth.Principal{Scope: scope, ID: controller, Role: auth.Controller}
	reviewer := auth.Principal{Scope: scope, ID: approver, Role: auth.Approver}
	sessions := agent.Sessions{DB: database}
	intents := agent.Intents{DB: database}
	approvals := agent.Approvals{DB: database}
	ctx := context.Background()
	start := func(key string) agent.Session {
		t.Helper()
		session, _, err := sessions.Start(ctx, p, agentID, key)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	session := start("session")
	makeProposal := func(key string, session agent.Session) agent.PaymentProposal {
		t.Helper()
		snapshot, _, err := intents.Create(ctx, p, agent.IntentRequest{
			SessionID: session.ID, MerchantID: "seller", MaxTotalMinor: 3000,
			Lines: []agent.RequestedLine{{ItemID: "api", Quantity: 1}},
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		approval, _, err := approvals.Grant(ctx, reviewer, snapshot.ID, snapshot.Digest, key)
		if err != nil {
			t.Fatal(err)
		}
		return agent.PaymentProposal{
			IntentID: snapshot.ID, ApprovalID: &approval.ID, SessionID: session.ID, MerchantID: snapshot.MerchantID,
			CartDigest: snapshot.Digest, AmountMinor: snapshot.AmountMinor, Currency: snapshot.Currency, LogicalPurchaseID: uuid.New(),
		}
	}
	proposal := makeProposal("first", session)
	api := handler(database)
	const proposePath = "/v1/payments/propose"
	const authorizePath = "/v1/payments/authorize"
	call := func(method, path, token, key string, body []byte) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			request.Header.Set("X-Idempotency-Key", key)
		}
		response := httptest.NewRecorder()
		api.ServeHTTP(response, request)
		return response
	}
	send := func(path, token, key string, proposal agent.PaymentProposal) *httptest.ResponseRecorder {
		body, err := json.Marshal(proposal)
		if err != nil {
			panic(err)
		}
		return call(http.MethodPost, path, token, key, body)
	}
	expect := func(response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("status=%d want=%d: %s", response.Code, status, response.Body.String())
		}
	}
	decode := func(response *httptest.ResponseRecorder) agent.PaymentDecision {
		t.Helper()
		var result agent.PaymentDecision
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		if result.StripeRequestSent || result.PolicyVersion != policy.PolicyVersion {
			t.Fatalf("unexpected provider or policy state: %+v", result)
		}
		return result
	}
	preview := send(proposePath, controllerToken, "", proposal)
	expect(preview, http.StatusOK)
	if got := decode(preview); got.Decision != "allow" || got.ID != nil || got.GrantID != nil {
		t.Fatalf("preview minted authority: %+v", got)
	}
	expect(send(authorizePath, controllerToken, "", proposal), http.StatusBadRequest)
	expect(send(authorizePath, approverToken, "reviewer", proposal), http.StatusForbidden)
	expect(send(authorizePath, peerToken, "peer", proposal), http.StatusNotFound)
	var previewWrites int
	if err := database.QueryRow(`SELECT count(*) FROM at_payment_decisions`).Scan(&previewWrites); err != nil || previewWrites != 0 {
		t.Fatalf("preview wrote durable decisions: count=%d err=%v", previewWrites, err)
	}
	for _, test := range []struct {
		key, reason string
		change      func(*agent.PaymentProposal)
	}{
		{"inflated-amount", policy.ReasonAmountLimitExceeded, func(r *agent.PaymentProposal) { r.AmountMinor = 4500 }},
		{"substituted-seller", policy.ReasonMerchantNotAllowed, func(r *agent.PaymentProposal) { r.MerchantID = "other-seller" }},
		{"substituted-currency", policy.ReasonCurrencyMismatch, func(r *agent.PaymentProposal) { r.Currency = "eur" }},
		{"substituted-cart", policy.ReasonCartDigestMismatch, func(r *agent.PaymentProposal) { r.CartDigest = "sha256:" + strings.Repeat("0", 64) }},
		{"changed-amount", policy.ReasonAmountMismatch, func(r *agent.PaymentProposal) { r.AmountMinor = 2400 }},
		{"foreign-session", policy.ReasonSessionMismatch, func(r *agent.PaymentProposal) { r.SessionID = uuid.New() }},
		{"wrong-approval", policy.ReasonApprovalMissing, func(r *agent.PaymentProposal) { wrong := uuid.New(); r.ApprovalID = &wrong }},
	} {
		modified := proposal
		test.change(&modified)
		response := send(authorizePath, controllerToken, test.key, modified)
		expect(response, http.StatusForbidden)
		got := decode(response)
		if got.ID == nil || got.Decision != "deny" || got.Reason != test.reason || got.GrantID != nil {
			t.Fatalf("%s: unexpected policy result: %+v", test.key, got)
		}
		if test.key == "inflated-amount" {
			decisionPath := "/v1/payments/decisions/" + got.ID.String()
			expect(call(http.MethodGet, decisionPath, outsiderToken, "", nil), http.StatusNotFound)
			read := call(http.MethodGet, decisionPath, auditorToken, "", nil)
			expect(read, http.StatusOK)
			if persisted := decode(read); persisted.Reason != got.Reason {
				t.Fatalf("denial evidence changed: %+v", persisted)
			}
		}
	}
	unapproved := proposal
	unapproved.ApprovalID = nil
	response := send(authorizePath, controllerToken, "no-approval", unapproved)
	expect(response, http.StatusForbidden)
	if got := decode(response); got.Decision != "required_human_approval" || got.GrantID != nil {
		t.Fatalf("missing approval produced authority: %+v", got)
	}

	type attempt struct {
		key      string
		proposal agent.PaymentProposal
		response *httptest.ResponseRecorder
	}
	const attempts = 6
	results := make(chan attempt, attempts)
	for i := range attempts {
		go func() {
			candidate := proposal
			candidate.LogicalPurchaseID = uuid.New()
			key := fmt.Sprintf("attempt-%d", i)
			results <- attempt{key, candidate, send(authorizePath, controllerToken, key, candidate)}
		}()
	}
	var winning attempt
	var grant agent.PaymentDecision
	allowed := 0
	for range attempts {
		result := <-results
		switch result.response.Code {
		case http.StatusOK:
			allowed++
			winning, grant = result, decode(result.response)
		case http.StatusForbidden:
			if denied := decode(result.response); denied.Reason != policy.ReasonApprovalAlreadyReserved || denied.GrantID != nil {
				t.Fatalf("concurrent contention returned unexpected denial: %+v", denied)
			}
		default:
			t.Fatalf("authorization status %d: %s", result.response.Code, result.response.Body.String())
		}
	}
	if allowed != 1 || grant.ID == nil || grant.GrantID == nil || grant.GrantStatus == nil || *grant.GrantStatus != "reserved" ||
		grant.ReservedMinor == nil || *grant.ReservedMinor != 2500 || grant.LogicalPurchaseID == nil ||
		*grant.LogicalPurchaseID != winning.proposal.LogicalPurchaseID {
		t.Fatalf("invalid single-use grant: allowed=%d grant=%+v", allowed, grant)
	}
	api = handler(database)
	retry := send(authorizePath, controllerToken, winning.key, winning.proposal)
	expect(retry, http.StatusOK)
	if got := decode(retry); got.GrantID == nil || *got.GrantID != *grant.GrantID {
		t.Fatalf("replayed authorization created another grant: %+v", got)
	}
	changed := winning.proposal
	changed.AmountMinor++
	expect(send(authorizePath, controllerToken, winning.key, changed), http.StatusConflict)
	second := makeProposal("second", start("second-session"))
	second.LogicalPurchaseID = winning.proposal.LogicalPurchaseID
	response = send(authorizePath, controllerToken, "reused-purchase", second)
	expect(response, http.StatusForbidden)
	if got := decode(response); got.Reason != policy.ReasonPurchaseAlreadyReserved {
		t.Fatalf("duplicate logical purchase was not denied: %+v", got)
	}

	if _, err := approvals.Revoke(ctx, reviewer, proposal.IntentID, *proposal.ApprovalID); err != nil {
		t.Fatal(err)
	}
	replay := send(authorizePath, controllerToken, winning.key, winning.proposal)
	expect(replay, http.StatusOK)
	if got := decode(replay); got.GrantID == nil || *got.GrantID != *grant.GrantID || got.GrantStatus == nil || *got.GrantStatus != "revoked" {
		t.Fatalf("historical allow hid revocation: %+v", got)
	}
	response = send(authorizePath, controllerToken, "after-revoke", winning.proposal)
	expect(response, http.StatusForbidden)
	if got := decode(response); got.Reason != policy.ReasonApprovalRevoked {
		t.Fatalf("revoked approval was not denied: %+v", got)
	}
	second.LogicalPurchaseID = uuid.New()
	sessionTestExec(t, database, `UPDATE at_catalog_prices SET unit_price_minor=2600 WHERE scope_id=$1 AND merchant_id='seller' AND item_id='api'`, scope)
	response = send(authorizePath, controllerToken, "after-reprice", second)
	expect(response, http.StatusForbidden)
	if got := decode(response); got.Reason != policy.ReasonStaleTerms {
		t.Fatalf("repriced terms were not denied: %+v", got)
	}
	closedSession := start("closed-session")
	closed := makeProposal("closed", closedSession)
	if _, err := sessions.End(ctx, p, closedSession.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	response = send(authorizePath, controllerToken, "after-close", closed)
	expect(response, http.StatusForbidden)
	if got := decode(response); got.Reason != policy.ReasonSessionInactive {
		t.Fatalf("closed session was not denied: %+v", got)
	}
	list := call(http.MethodGet, "/v1/dashboard/decisions", auditorToken, "", nil)
	expect(list, http.StatusOK)
	var visible struct{ Decisions []dashboardDecision }
	if err := json.NewDecoder(list.Body).Decode(&visible); err != nil || len(visible.Decisions) == 0 {
		t.Fatalf("dashboard decisions: %+v %v", visible, err)
	}
	list = call(http.MethodGet, "/v1/dashboard/decisions", outsiderToken, "", nil)
	expect(list, http.StatusOK)
	if err := json.NewDecoder(list.Body).Decode(&visible); err != nil || len(visible.Decisions) != 0 {
		t.Fatalf("foreign scope saw decisions: %+v %v", visible, err)
	}
	timelinePath := "/v1/dashboard/intents/" + winning.proposal.IntentID.String() + "/timeline"
	expect(call(http.MethodGet, timelinePath, outsiderToken, "", nil), http.StatusNotFound)
	trace := call(http.MethodGet, timelinePath, auditorToken, "", nil)
	expect(trace, http.StatusOK)
	var timeline struct{ Events []dashboardEvent }
	if err := json.NewDecoder(trace.Body).Decode(&timeline); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range timeline.Events {
		found = found || event.Kind == "approval.revoked"
	}
	if !found {
		t.Fatal("scoped timeline did not include approval revocation")
	}
	var grants, coreWrites int
	if err := database.QueryRow(`SELECT (SELECT count(*) FROM at_payment_decisions WHERE grant_id IS NOT NULL),
		(SELECT count(*) FROM purchases) + (SELECT count(*) FROM payment_requests) + (SELECT count(*) FROM payment_attempts)`).Scan(&grants, &coreWrites); err != nil ||
		grants != 1 || coreWrites != 0 {
		t.Fatalf("authorization did not preserve the provider boundary: grants=%d core=%d err=%v", grants, coreWrites, err)
	}
	t.Run("session_budget_and_local_release", func(t *testing.T) {
		budgetSession := start("budget-session")
		budgetPath := "/v1/agent-sessions/" + budgetSession.ID.String() + "/payment-budget"
		body := []byte(`{"currency":"usd","maximum_minor":3000}`)
		expect(call(http.MethodPost, budgetPath, controllerToken, "", body), http.StatusForbidden)
		expect(call(http.MethodPost, budgetPath, approverToken, "", body), http.StatusOK)
		first := makeProposal("budget-first", budgetSession)
		second := makeProposal("budget-second", budgetSession)
		a := send(authorizePath, controllerToken, "budget-first", first)
		expect(a, http.StatusOK)
		b := send(authorizePath, controllerToken, "budget-second", second)
		expect(b, http.StatusForbidden)
		if got := decode(b); got.Reason != policy.ReasonCumulativeBudgetExceeded {
			t.Fatalf("expected cumulative ceiling rejection: %+v", got)
		}
		if _, err := approvals.Revoke(ctx, reviewer, first.IntentID, *first.ApprovalID); err != nil {
			t.Fatal(err)
		}
		replay := send(authorizePath, controllerToken, "budget-first", first)
		expect(replay, http.StatusOK)
		if got := decode(replay); got.ReservationState == nil || *got.ReservationState != "released" {
			t.Fatalf("expected only the unprepared request to release capacity: %+v", got)
		}
		expect(send(authorizePath, controllerToken, "budget-second-retry", second), http.StatusOK)
	})
	t.Run("reusable_human_approval", func(t *testing.T) {
		s := start("reusable-session")
		it, _, err := intents.Create(ctx, p, agent.IntentRequest{SessionID: s.ID, MerchantID: "seller", MaxTotalMinor: 6000,
			Lines: []agent.RequestedLine{{ItemID: "api", Quantity: 1}}}, "reusable-intent")
		if err != nil {
			t.Fatal(err)
		}
		grantPath := "/v1/intents/" + it.ID.String() + "/reusable-approval"
		request := []byte(fmt.Sprintf(`{"digest":%q,"maximum_uses":3}`, it.Digest))
		reply := call(http.MethodPost, grantPath, approverToken, "reusable-approval", request)
		expect(reply, http.StatusCreated)
		var approval agent.Approval
		if err := json.NewDecoder(reply.Body).Decode(&approval); err != nil || approval.UsePolicy != "reusable" {
			t.Fatalf("reusable approval: %+v %v", approval, err)
		}
		proposal := agent.PaymentProposal{IntentID: it.ID, SessionID: s.ID, ApprovalID: &approval.ID,
			MerchantID: it.MerchantID, CartDigest: it.Digest, AmountMinor: it.AmountMinor, Currency: it.Currency}
		outcomes := make(chan *httptest.ResponseRecorder, 3)
		for index := range 3 {
			next := proposal
			next.LogicalPurchaseID = uuid.New()
			go func() { outcomes <- send(authorizePath, controllerToken, fmt.Sprintf("reusable-%d", index), next) }()
		}
		allowed := 0
		for range 3 {
			reply := <-outcomes
			if reply.Code == http.StatusOK {
				allowed++
				continue
			}
			expect(reply, http.StatusForbidden)
			if got := decode(reply); got.Reason != policy.ReasonCumulativeBudgetExceeded {
				t.Fatalf("reusable ceiling: %+v", got)
			}
		}
		if allowed != 2 {
			t.Fatalf("expected two 2600 reservations under 6000, got %d", allowed)
		}
	})
}
