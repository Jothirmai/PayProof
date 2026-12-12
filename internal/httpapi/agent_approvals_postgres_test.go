package httpapi

import (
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
)

func TestAgentTrustApprovalsPostgres(t *testing.T) {
	database := sessionTestDatabase(t)
	scope, otherScope := uuid.New(), uuid.New()
	controller, peer, reviewer, secondReviewer, auditor, outsider := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	controllerToken := sessionTestPrincipal(t, database, scope, controller, auth.Controller)
	peerToken := sessionTestPrincipal(t, database, scope, peer, auth.Controller)
	reviewerToken := sessionTestPrincipal(t, database, scope, reviewer, auth.Approver)
	secondToken := sessionTestPrincipal(t, database, scope, secondReviewer, auth.Approver)
	auditToken := sessionTestPrincipal(t, database, scope, auditor, auth.Auditor)
	outsiderToken := sessionTestPrincipal(t, database, otherScope, outsider, auth.Approver)
	agentID := uuid.New()
	sessionTestExec(t, database, `INSERT INTO at_agents(scope_id,id,controller_id) VALUES ($1,$2,$3)`, scope, agentID, controller)
	sessionTestExec(t, database, `INSERT INTO trusted_merchants(merchant_id,stripe_account_id) VALUES ('seller','acct_original')`)
	sessionTestExec(t, database, `INSERT INTO at_catalog_merchants(scope_id,merchant_id,stripe_account_id,currency)
		VALUES ($1,'seller','acct_original','usd')`, scope)
	sessionTestExec(t, database, `INSERT INTO at_catalog_prices(scope_id,merchant_id,item_id,unit_price_minor)
		VALUES ($1,'seller','api',2500)`, scope)
	principal := auth.Principal{Scope: scope, ID: controller, Role: auth.Controller}
	sessions := agent.Sessions{DB: database}
	intents := agent.Intents{DB: database}
	session, _, err := sessions.Start(context.Background(), principal, agentID, "session")
	if err != nil {
		t.Fatal(err)
	}
	draft := func(key string) agent.IntentSnapshot {
		t.Helper()
		snapshot, _, err := intents.Create(context.Background(), principal, agent.IntentRequest{
			SessionID: session.ID, MerchantID: "seller", MaxTotalMinor: 3000,
			Lines: []agent.RequestedLine{{ItemID: "api", Quantity: 1}},
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	first, stale := draft("first"), draft("stale")
	api := handler(database)
	call := func(method, path, token, key, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			request.Header.Set("X-Idempotency-Key", key)
		}
		response := httptest.NewRecorder()
		api.ServeHTTP(response, request)
		return response
	}
	expect := func(response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("status=%d want=%d: %s", response.Code, status, response.Body.String())
		}
	}
	intentPath := "/v1/intents/" + first.ID.String()
	path := intentPath + "/approvals"
	body := fmt.Sprintf(`{"digest":%q}`, first.Digest)
	expect(call(http.MethodGet, intentPath, reviewerToken, "", ""), http.StatusOK)
	for _, token := range []string{controllerToken, auditToken} {
		expect(call(http.MethodPost, path, token, "forbidden", body), http.StatusForbidden)
	}
	expect(call(http.MethodPost, path, outsiderToken, "foreign", body), http.StatusNotFound)
	expect(call(http.MethodPost, path, reviewerToken, "", body), http.StatusBadRequest)
	expect(call(http.MethodPost, path, reviewerToken, "unreviewed", fmt.Sprintf(`{"digest":"sha256:%064d"}`, 0)), http.StatusBadRequest)
	expect(call(http.MethodPost, path, reviewerToken, "duplicate", fmt.Sprintf(`{"digest":%q,"digest":%q}`, first.Digest, first.Digest)), http.StatusBadRequest)

	const attempts = 6
	responses := make(chan *httptest.ResponseRecorder, attempts)
	for i := range attempts {
		go func() {
			if i%2 == 0 {
				responses <- call(http.MethodPost, path, reviewerToken, "grant", body)
				return
			}
			responses <- call(http.MethodPost, intentPath+"/approve", reviewerToken, "grant", body)
		}()
	}
	var approval agent.Approval
	decode := func(response *httptest.ResponseRecorder) agent.Approval {
		t.Helper()
		var result agent.Approval
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	created := 0
	for range attempts {
		response := <-responses
		if response.Code == http.StatusCreated {
			created++
		} else {
			expect(response, http.StatusOK)
		}
		result := decode(response)
		if approval.ID == uuid.Nil {
			approval = result
		}
		if result.ID != approval.ID || result.Digest != first.Digest || result.IntentID != first.ID ||
			result.ApproverID != reviewer || result.Status != "granted" || result.UsePolicy != "single_use" ||
			!result.ExpiresAt.Equal(first.ExpiresAt) || !result.GrantedAt.Before(result.ExpiresAt) {
			t.Fatalf("unexpected approval: %+v", result)
		}
	}
	if created != 1 || approval.ID == uuid.Nil {
		t.Fatalf("created=%d id=%s", created, approval.ID)
	}
	expect(call(http.MethodPost, path, secondToken, "other-reviewer", body), http.StatusConflict)
	stalePath := "/v1/intents/" + stale.ID.String() + "/approvals"
	expect(call(http.MethodPost, stalePath, reviewerToken, "grant", fmt.Sprintf(`{"digest":%q}`, stale.Digest)), http.StatusConflict)
	if snapshot, err := intents.Get(context.Background(), principal, first.ID); err != nil || snapshot.Status != "approved" {
		t.Fatalf("intent did not reflect approval: status=%s err=%v", snapshot.Status, err)
	}

	approvalPath := path + "/" + approval.ID.String()
	expect(call(http.MethodGet, approvalPath, controllerToken, "", ""), http.StatusOK)
	expect(call(http.MethodGet, approvalPath, peerToken, "", ""), http.StatusNotFound)
	expect(call(http.MethodGet, approvalPath, auditToken, "", ""), http.StatusOK)
	expect(call(http.MethodGet, approvalPath, outsiderToken, "", ""), http.StatusNotFound)
	expect(call(http.MethodPost, approvalPath+"/revoke", controllerToken, "", ""), http.StatusForbidden)
	expect(call(http.MethodPost, stalePath+"/"+approval.ID.String()+"/revoke", reviewerToken, "", ""), http.StatusNotFound)

	sessionTestExec(t, database, `UPDATE at_catalog_prices SET unit_price_minor=2600 WHERE scope_id=$1 AND merchant_id='seller' AND item_id='api'`, scope)
	response := call(http.MethodPost, stalePath, reviewerToken, "stale", fmt.Sprintf(`{"digest":%q}`, stale.Digest))
	expect(response, http.StatusConflict)
	if !strings.Contains(response.Body.String(), "STALE_TERMS") {
		t.Fatalf("stale terms response: %s", response.Body.String())
	}
	fresh := draft("fresh")
	freshPath := "/v1/intents/" + fresh.ID.String() + "/approvals"
	freshBody := fmt.Sprintf(`{"digest":%q}`, fresh.Digest)
	contenders := make(chan *httptest.ResponseRecorder, 2)
	go func() { contenders <- call(http.MethodPost, freshPath, reviewerToken, "fresh-first", freshBody) }()
	go func() { contenders <- call(http.MethodPost, freshPath, secondToken, "fresh-second", freshBody) }()
	statusCounts := map[int]int{}
	for range 2 {
		statusCounts[(<-contenders).Code]++
	}
	if statusCounts[http.StatusCreated] != 1 || statusCounts[http.StatusConflict] != 1 {
		t.Fatalf("competing reviewers did not admit exactly one approval: %v", statusCounts)
	}
	closed := draft("closed")
	expect(call(http.MethodPost, "/v1/agent-sessions/"+session.ID.String()+"/close", controllerToken, "", ""), http.StatusOK)
	expect(call(http.MethodPost, "/v1/intents/"+closed.ID.String()+"/approvals", reviewerToken, "closed", fmt.Sprintf(`{"digest":%q}`, closed.Digest)), http.StatusConflict)

	response = call(http.MethodPost, approvalPath+"/revoke", secondToken, "", "")
	expect(response, http.StatusOK)
	revoked := decode(response)
	if revoked.Status != "revoked" || revoked.RevokedBy == nil || *revoked.RevokedBy != secondReviewer ||
		revoked.RevokedAt == nil || revoked.RevokedAt.Before(revoked.GrantedAt) {
		t.Fatalf("unexpected revocation: %+v", revoked)
	}
	api = handler(database)
	retry := call(http.MethodPost, approvalPath+"/revoke", reviewerToken, "", "")
	expect(retry, http.StatusOK)
	if result := decode(retry); result.RevokedBy == nil || *result.RevokedBy != secondReviewer ||
		result.RevokedAt == nil || !result.RevokedAt.Equal(*revoked.RevokedAt) {
		t.Fatalf("retry changed revocation provenance: %+v", result)
	}
	replay := call(http.MethodPost, path, reviewerToken, "grant", body)
	expect(replay, http.StatusOK)
	if result := decode(replay); result.ID != approval.ID || result.Status != "revoked" {
		t.Fatalf("grant replay restored authority: %+v", result)
	}
	if snapshot, err := intents.Get(context.Background(), principal, first.ID); err != nil || snapshot.Status != "revoked" {
		t.Fatalf("intent did not reflect revocation: status=%s err=%v", snapshot.Status, err)
	}
	if _, err := database.Exec(`DELETE FROM at_approval_revocations WHERE approval_id=$1`, approval.ID); err == nil {
		t.Fatal("database allowed removal of an approval revocation")
	}
	var coreWrites int
	if err := database.QueryRow(`SELECT (SELECT count(*) FROM intents)
		+ (SELECT count(*) FROM approvals) + (SELECT count(*) FROM approved_quotes)
		+ (SELECT count(*) FROM payment_requests)`).Scan(&coreWrites); err != nil || coreWrites != 0 {
		t.Fatalf("human approval created core payment authority: count=%d err=%v", coreWrites, err)
	}
}
