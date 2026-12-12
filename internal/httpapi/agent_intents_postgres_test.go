package httpapi

import (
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

func TestAgentTrustIntentSnapshotsPostgres(t *testing.T) {
	database := sessionTestDatabase(t)
	scope, otherScope := uuid.New(), uuid.New()
	controller, peer, auditor, outsider := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	token := sessionTestPrincipal(t, database, scope, controller, auth.Controller)
	peerToken := sessionTestPrincipal(t, database, scope, peer, auth.Controller)
	auditToken := sessionTestPrincipal(t, database, scope, auditor, auth.Auditor)
	otherToken := sessionTestPrincipal(t, database, otherScope, outsider, auth.Auditor)
	agentID := uuid.New()
	sessionTestExec(t, database, `INSERT INTO at_agents(scope_id,id,controller_id) VALUES ($1,$2,$3)`, scope, agentID, controller)
	sessionTestExec(t, database, `INSERT INTO trusted_merchants(merchant_id,stripe_account_id)
		VALUES ('seller','acct_original'), ('other-seller','acct_other')`)
	sessionTestExec(t, database, `INSERT INTO at_catalog_merchants(scope_id,merchant_id,stripe_account_id,currency,tax_minor,fees_minor)
		VALUES ($1,'seller','acct_original','usd',100,50), ($2,'other-seller','acct_other','usd',0,0)`, scope, otherScope)
	sessionTestExec(t, database, `INSERT INTO at_catalog_prices(scope_id,merchant_id,item_id,unit_price_minor)
		VALUES ($1,'seller','api',2000), ($1,'seller','support',350), ($1,'seller','overflow',9223372036854775807),
		       ($2,'other-seller','api',2000)`, scope, otherScope)

	api := handler(database)
	call := func(method, path, bearer, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		if key != "" {
			req.Header.Set("X-Idempotency-Key", key)
		}
		response := httptest.NewRecorder()
		api.ServeHTTP(response, req)
		return response
	}
	expect := func(response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Fatalf("status=%d want=%d: %s", response.Code, status, response.Body.String())
		}
	}
	start := func(key string) agent.Session {
		t.Helper()
		response := call(http.MethodPost, "/v1/agent-sessions", token, key, fmt.Sprintf(`{"agent_id":%q}`, agentID))
		expect(response, http.StatusCreated)
		var session agent.Session
		if err := json.NewDecoder(response.Body).Decode(&session); err != nil {
			t.Fatal(err)
		}
		return session
	}
	session := start("session")
	const path = "/v1/intents"
	proposal := func(seller string, ceiling int64, lines string) string {
		return fmt.Sprintf(`{"session_id":%q,"merchant_id":%q,"max_total_minor":%d,"lines":%s}`, session.ID, seller, ceiling, lines)
	}
	cart := `[{"item_id":"support","quantity":1},{"item_id":"api","quantity":1}]`
	reordered := `[{"quantity":1,"item_id":"api"},{"quantity":1,"item_id":"support"}]`
	body := proposal("seller", 3000, cart)
	expect(call(http.MethodPost, path, token, "", body), http.StatusBadRequest)
	expect(call(http.MethodPost, path, peerToken, "peer", body), http.StatusNotFound)
	expect(call(http.MethodPost, path, auditToken, "audit", body), http.StatusForbidden)
	expect(call(http.MethodPost, path, token, "foreign", proposal("other-seller", 3000, cart)), http.StatusUnprocessableEntity)
	expect(call(http.MethodPost, path, token, "ceiling", proposal("seller", 2499, cart)), http.StatusUnprocessableEntity)
	expect(call(http.MethodPost, path, token, "overflow", proposal("seller", 9223372036854775807, `[{"item_id":"overflow","quantity":2}]`)), http.StatusUnprocessableEntity)
	for _, malformed := range []string{
		strings.Replace(body, `"quantity":1`, `"quantity":1,"unit_price_minor":1`, 1),
		strings.Replace(body, `"quantity":1`, `"quantity":1,"quantity":2`, 1),
		strings.Replace(body, `"quantity":1`, `"quantity":1.5`, 1),
		strings.Replace(body, `"merchant_id":"seller"`, `"merchant_id":"seller","merchant_id":"other-seller"`, 1),
		proposal("seller", 3000, `[{"item_id":"api","quantity":1},{"item_id":"api","quantity":2}]`),
	} {
		expect(call(http.MethodPost, path, token, "malformed", malformed), http.StatusBadRequest)
	}

	decode := func(response *httptest.ResponseRecorder) agent.IntentSnapshot {
		t.Helper()
		var snapshot agent.IntentSnapshot
		if err := json.NewDecoder(response.Body).Decode(&snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	const attempts = 6
	responses := make(chan *httptest.ResponseRecorder, attempts)
	for i := range attempts {
		go func() {
			lines := cart
			if i%2 == 1 {
				lines = reordered
			}
			responses <- call(http.MethodPost, path, token, "purchase", proposal("seller", 3000, lines))
		}()
	}
	var snapshot agent.IntentSnapshot
	created := 0
	for range attempts {
		response := <-responses
		if response.Code == http.StatusCreated {
			created++
		} else {
			expect(response, http.StatusOK)
		}
		got := decode(response)
		if snapshot.ID == uuid.Nil {
			snapshot = got
		}
		if got.ID != snapshot.ID || got.Digest != snapshot.Digest || got.SessionID != session.ID ||
			got.AmountMinor != 2500 || got.MaxTotalMinor != 3000 || got.Currency != "usd" || got.StripeAccount != "acct_original" ||
			got.Status != "pending_approval" || !got.ExpiresAt.Equal(session.ExpiresAt) ||
			len(got.Lines) != 2 || got.Lines[0].ItemID != "api" || got.Lines[0].UnitPriceMinor != 2000 {
			t.Fatalf("unexpected intent snapshot: %+v", got)
		}
	}
	if created != 1 || !strings.HasPrefix(snapshot.Digest, "sha256:") || len(snapshot.Digest) != 71 {
		t.Fatalf("created=%d digest=%q", created, snapshot.Digest)
	}
	expect(call(http.MethodPost, path, token, "purchase", proposal("seller", 3001, cart)), http.StatusConflict)
	equivalent := call(http.MethodPost, path, token, "equivalent", proposal("seller", 3000, reordered))
	expect(equivalent, http.StatusCreated)
	if got := decode(equivalent); got.ID == snapshot.ID || got.Digest != snapshot.Digest {
		t.Fatalf("equivalent terms did not produce the same digest: %+v", got)
	}
	intentPath := path + "/" + snapshot.ID.String()
	expect(call(http.MethodGet, intentPath, peerToken, "", ""), http.StatusNotFound)
	expect(call(http.MethodGet, intentPath, otherToken, "", ""), http.StatusNotFound)
	expect(call(http.MethodGet, intentPath, auditToken, "", ""), http.StatusOK)
	if _, err := database.Exec(`UPDATE at_intent_snapshots SET terms='{}' WHERE id=$1`, snapshot.ID); err == nil {
		t.Fatal("database allowed mutation of a persisted snapshot")
	}

	sessionTestExec(t, database, `UPDATE at_catalog_prices SET unit_price_minor=2100 WHERE scope_id=$1 AND merchant_id='seller' AND item_id='api'`, scope)
	api = handler(database)
	replay := call(http.MethodPost, path, token, "purchase", body)
	expect(replay, http.StatusOK)
	if got := decode(replay); got.ID != snapshot.ID || got.Digest != snapshot.Digest || got.AmountMinor != 2500 {
		t.Fatalf("price update changed a persisted snapshot: %+v", got)
	}
	newResponse := call(http.MethodPost, path, token, "repriced", body)
	expect(newResponse, http.StatusCreated)
	if got := decode(newResponse); got.Digest == snapshot.Digest || got.AmountMinor != 2600 {
		t.Fatalf("new intent did not use the current price: %+v", got)
	}
	expect(call(http.MethodPost, "/v1/agent-sessions/"+session.ID.String()+"/revoke", token, "", ""), http.StatusOK)
	expect(call(http.MethodPost, path, token, "after-revoke", body), http.StatusConflict)
	expect(call(http.MethodPost, path, token, "purchase", body), http.StatusOK)
	session = start("expiring")
	sessionTestExec(t, database, `UPDATE at_sessions SET expires_at=created_at+interval '1 microsecond' WHERE scope_id=$1 AND id=$2`, scope, session.ID)
	expect(call(http.MethodPost, path, token, "after-expiry", proposal("seller", 3000, cart)), http.StatusConflict)
	var coreWrites int
	if err := database.QueryRow(`SELECT (SELECT count(*) FROM intents)
		+ (SELECT count(*) FROM approved_quotes) + (SELECT count(*) FROM payment_requests)`).Scan(&coreWrites); err != nil || coreWrites != 0 {
		t.Fatalf("intent preview created core payment authority: count=%d err=%v", coreWrites, err)
	}
}
