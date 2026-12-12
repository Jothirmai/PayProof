package httpapi

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/migrations"
)

func TestAgentTrustSessionLifecyclePostgres(t *testing.T) {
	database := sessionTestDatabase(t)
	scope, otherScope, controller, peer, auditor, outsider := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	agentID, secondAgent := uuid.New(), uuid.New()
	controllerToken := sessionTestPrincipal(t, database, scope, controller, auth.Controller)
	peerToken := sessionTestPrincipal(t, database, scope, peer, auth.Controller)
	auditorToken := sessionTestPrincipal(t, database, scope, auditor, auth.Auditor)
	outsiderToken := sessionTestPrincipal(t, database, otherScope, outsider, auth.Auditor)
	for _, id := range []uuid.UUID{agentID, secondAgent} {
		sessionTestExec(t, database, `INSERT INTO at_agents(scope_id,id,controller_id) VALUES ($1,$2,$3)`, scope, id, controller)
	}

	api := handler(database)
	call := func(method, path, token, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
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
	const path = "/v1/agent-sessions"
	body := `{"agent_id":"` + agentID.String() + `"}`
	expect(call(http.MethodPost, path, "", "op", body), http.StatusUnauthorized)
	expect(call(http.MethodPost, path, auditorToken, "op", body), http.StatusForbidden)
	expect(call(http.MethodPost, path, peerToken, "op", body), http.StatusNotFound)
	expect(call(http.MethodPost, path, controllerToken, "op", `{"agent_id":"`+agentID.String()+`","agent_id":"`+agentID.String()+`"}`), http.StatusBadRequest)

	const requests = 8
	responses := make(chan *httptest.ResponseRecorder, requests)
	for range requests {
		go func() { responses <- call(http.MethodPost, path, controllerToken, "op", body) }()
	}
	var created int
	var sessionID uuid.UUID
	for range requests {
		response := <-responses
		if response.Code == http.StatusCreated {
			created++
		} else {
			expect(response, http.StatusOK)
		}
		var session agent.Session
		if err := json.NewDecoder(response.Body).Decode(&session); err != nil {
			t.Fatal(err)
		}
		if sessionID == uuid.Nil {
			sessionID = session.ID
		}
		if session.ID != sessionID || session.AgentID != agentID || session.Status != "active" || session.ExpiresAt.Sub(session.CreatedAt) != 15*time.Minute {
			t.Fatalf("unexpected session: %+v", session)
		}
	}
	if created != 1 || sessionID == uuid.Nil {
		t.Fatalf("created=%d session=%s", created, sessionID)
	}
	sessionPath := path + "/" + sessionID.String()
	expect(call(http.MethodPost, path, controllerToken, "op", `{"agent_id":"`+secondAgent.String()+`"}`), http.StatusConflict)
	expect(call(http.MethodGet, sessionPath, peerToken, "", ""), http.StatusNotFound)
	expect(call(http.MethodGet, sessionPath+"/audit", outsiderToken, "", ""), http.StatusNotFound)
	expect(call(http.MethodGet, sessionPath+"/audit", auditorToken, "", ""), http.StatusOK)
	expect(call(http.MethodPost, sessionPath+"/close", auditorToken, "", ""), http.StatusForbidden)

	sessionTestExec(t, database, `ALTER TABLE at_session_audit ADD CONSTRAINT force_audit_failure CHECK (event_type = 'session.created')`)
	expect(call(http.MethodPost, sessionPath+"/close", controllerToken, "", ""), http.StatusInternalServerError)
	response := call(http.MethodGet, sessionPath, controllerToken, "", "")
	expect(response, http.StatusOK)
	var s agent.Session
	if err := json.NewDecoder(response.Body).Decode(&s); err != nil || s.Status != "active" {
		t.Fatalf("failed audit write retained a terminal state: %+v %v", s, err)
	}
	sessionTestExec(t, database, `ALTER TABLE at_session_audit DROP CONSTRAINT force_audit_failure`)

	end := make(chan *httptest.ResponseRecorder, 2)
	go func() { end <- call(http.MethodPost, sessionPath+"/close", controllerToken, "", "") }()
	go func() { end <- call(http.MethodPost, sessionPath+"/revoke", controllerToken, "", "") }()
	var terminal agent.Session
	for range 2 {
		response := <-end
		if response.Code == http.StatusOK {
			if err := json.NewDecoder(response.Body).Decode(&terminal); err != nil {
				t.Fatal(err)
			}
		} else {
			expect(response, http.StatusConflict)
		}
	}
	switch terminal.Status {
	case "closed":
		expect(call(http.MethodPost, sessionPath+"/close", controllerToken, "", ""), http.StatusOK)
	case "revoked":
		expect(call(http.MethodPost, sessionPath+"/revoke", controllerToken, "", ""), http.StatusOK)
	default:
		t.Fatalf("unexpected terminal state: %+v", terminal)
	}

	api = handler(database)
	response = call(http.MethodGet, sessionPath+"/audit", auditorToken, "", "")
	expect(response, http.StatusOK)
	var events []agent.SessionEvent
	if err := json.NewDecoder(response.Body).Decode(&events); err != nil ||
		len(events) != 2 || events[0].Type != "session.created" || events[1].Type != "session."+terminal.Status ||
		events[0].AgentID != agentID || events[1].AgentID != agentID || events[1].PreviousHash != events[0].Hash {
		t.Fatalf("unexpected audit after handler restart: %+v %v", events, err)
	}
	sessionTestExec(t, database, `UPDATE at_sessions SET agent_id=$3 WHERE scope_id=$1 AND id=$2`, scope, sessionID, secondAgent)
	expect(call(http.MethodGet, sessionPath+"/audit", auditorToken, "", ""), http.StatusInternalServerError)
	sessionTestExec(t, database, `UPDATE at_sessions SET agent_id=$3 WHERE scope_id=$1 AND id=$2`, scope, sessionID, agentID)
	sessionTestExec(t, database, `DELETE FROM at_session_audit WHERE scope_id=$1 AND session_id=$2 AND sequence=2`, scope, sessionID)
	expect(call(http.MethodGet, sessionPath+"/audit", auditorToken, "", ""), http.StatusInternalServerError)

	response = call(http.MethodPost, path, controllerToken, "expiry", body)
	expect(response, http.StatusCreated)
	if err := json.NewDecoder(response.Body).Decode(&s); err != nil {
		t.Fatal(err)
	}
	sessionTestExec(t, database, `UPDATE at_sessions SET expires_at=created_at+interval '1 microsecond' WHERE scope_id=$1 AND id=$2`, scope, s.ID)
	expect(call(http.MethodPost, path+"/"+s.ID.String()+"/revoke", controllerToken, "", ""), http.StatusConflict)
	sessionTestExec(t, database, `UPDATE at_principals SET disabled_at=clock_timestamp() WHERE scope_id=$1 AND id=$2`, scope, controller)
	expect(call(http.MethodGet, sessionPath, controllerToken, "", ""), http.StatusUnauthorized)
}

func TestPrincipalCredentialRotationPostgres(t *testing.T) {
	database := sessionTestDatabase(t)
	scope, principal := uuid.New(), uuid.New()
	original := sessionTestPrincipal(t, database, scope, principal, auth.Controller)
	newScope, newID := uuid.New(), uuid.New()
	replacement := hex.EncodeToString(append(newScope[:], newID[:]...))
	replaced, err := auth.TokenDigest(replacement)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sessionTestExec(t, database, `UPDATE at_principals SET token_digest=$1 WHERE scope_id=$2 AND id=$3`, replaced[:], scope, principal)
	if _, err := auth.Authenticate(ctx, database, "Bearer "+original); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("retired token still authenticates: %v", err)
	}
	current, err := auth.Authenticate(ctx, database, "Bearer "+replacement)
	if err != nil || current.Scope != scope || current.ID != principal || current.Role != auth.Controller {
		t.Fatalf("rotation changed the principal identity: %+v %v", current, err)
	}
	retired, err := auth.TokenDigest(original)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, `INSERT INTO at_principals(scope_id,id,role,token_digest) VALUES($1,$2,'controller',$3)`, newScope, newID, retired[:]); err == nil {
		t.Fatal("retired token was reissued to a different principal")
	}
	if _, err := database.ExecContext(ctx, `UPDATE at_principals SET token_digest=$1 WHERE scope_id=$2 AND id=$3`, retired[:], scope, principal); err == nil {
		t.Fatal("retired token was restored after rotation")
	}
	if _, err := auth.Authenticate(ctx, database, "Bearer "+replacement); err != nil {
		t.Fatalf("failed rotation changed surviving credential: %v", err)
	}
	sessionTestExec(t, database, `UPDATE at_principals SET disabled_at=clock_timestamp() WHERE scope_id=$1 AND id=$2`, scope, principal)
	if _, err := auth.Authenticate(ctx, database, "Bearer "+replacement); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("revoked credential still authenticates: %v", err)
	}
}

func sessionTestDatabase(t *testing.T) *sql.DB {
	t.Helper()
	if os.Getenv("INTENTGUARD_QUEUE_TEST") != "1" || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Skip("requires isolated PostgreSQL integration database")
	}
	cfg, err := pgx.ParseConfig(os.Getenv("INTENTGUARD_DB_DSN"))
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { admin.Close() })
	schema := pgx.Identifier{"at_" + strings.ReplaceAll(uuid.NewString(), "-", "")}.Sanitize()
	sessionTestExec(t, admin, "CREATE SCHEMA "+schema)
	t.Cleanup(func() { sessionTestExec(t, admin, "DROP SCHEMA "+schema+" CASCADE") })
	cfg.RuntimeParams["search_path"] = schema
	database := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { database.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := migrations.Apply(ctx, database); err != nil {
		t.Fatal(err)
	}
	return database
}

func sessionTestExec(t *testing.T, database *sql.DB, query string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := database.ExecContext(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func sessionTestPrincipal(t *testing.T, database *sql.DB, scope, id uuid.UUID, role string) string {
	t.Helper()
	token := hex.EncodeToString(append(scope[:], id[:]...))
	digest, err := auth.TokenDigest(token)
	if err != nil {
		t.Fatal(err)
	}
	sessionTestExec(t, database, `INSERT INTO at_principals(scope_id,id,role,token_digest) VALUES ($1,$2,$3,$4)`, scope, id, role, digest[:])
	return token
}
