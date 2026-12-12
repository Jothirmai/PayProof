package httpapi

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
)

func requireAgentIdentity(database *sql.DB, run func(http.ResponseWriter, *http.Request, auth.Principal, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requestID := uuid.NewString()
		w.Header().Set("X-Request-ID", requestID)
		w.Header().Set("Cache-Control", "no-store")
		headers := r.Header.Values("Authorization")
		if len(headers) != 1 {
			sessionError(w, requestID, auth.ErrUnauthenticated)
			return
		}
		principal, err := auth.Authenticate(r.Context(), database, headers[0])
		if err != nil {
			sessionError(w, requestID, err)
			return
		}
		run(w, r, principal, requestID)
	}
}

func registerSessions(mux *http.ServeMux, database *sql.DB) {
	sessions := agent.Sessions{DB: database}
	mux.HandleFunc("POST /v1/agent-sessions", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		keys := r.Header.Values("X-Idempotency-Key")
		if len(keys) != 1 || !validSessionKey(keys[0]) {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "A valid idempotency key is required.")
			return
		}
		agentID, err := decodeAgentID(w, r)
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_REQUEST", "Expected a JSON object containing an agent_id UUID.")
			return
		}
		session, created, err := sessions.Start(r.Context(), p, agentID, keys[0])
		if err != nil {
			sessionError(w, requestID, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		w.Header().Set("Location", "/v1/agent-sessions/"+session.ID.String())
		writeSessionJSON(w, status, session)
	}))

	type sessionAction func(*http.Request, auth.Principal, uuid.UUID) (any, error)
	withSessionID := func(run sessionAction) http.HandlerFunc {
		return requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
			id, err := parseSessionUUID(r.PathValue("id"))
			if err != nil {
				writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_SESSION_ID", "Expected a session UUID.")
				return
			}
			value, err := run(r, p, id)
			if err != nil {
				sessionError(w, requestID, err)
				return
			}
			writeSessionJSON(w, http.StatusOK, value)
		})
	}
	mux.HandleFunc("GET /v1/agent-sessions/{id}", withSessionID(func(r *http.Request, p auth.Principal, id uuid.UUID) (any, error) {
		return sessions.Get(r.Context(), p, id)
	}))
	mux.HandleFunc("GET /v1/agent-sessions/{id}/audit", withSessionID(func(r *http.Request, p auth.Principal, id uuid.UUID) (any, error) {
		return sessions.Audit(r.Context(), p, id)
	}))
	mux.HandleFunc("GET /v1/agent-sessions/{id}/tool-audit", withSessionID(func(r *http.Request, p auth.Principal, id uuid.UUID) (any, error) {
		return (agent.ToolLoop{DB: database}).Audit(r.Context(), p, id)
	}))
	mux.HandleFunc("POST /v1/agent-sessions/{id}/close", withSessionID(func(r *http.Request, p auth.Principal, id uuid.UUID) (any, error) {
		return sessions.End(r.Context(), p, id, "closed")
	}))
	mux.HandleFunc("POST /v1/agent-sessions/{id}/revoke", withSessionID(func(r *http.Request, p auth.Principal, id uuid.UUID) (any, error) {
		return sessions.End(r.Context(), p, id, "revoked")
	}))
	mux.HandleFunc("POST /v1/agent-sessions/{id}/payment-budget", withSessionID(func(r *http.Request, p auth.Principal, id uuid.UUID) (any, error) {
		var budget agent.PaymentBudget
		if decodeRequiredObject(http.MaxBytesReader(nil, r.Body, 1024), map[string]any{"currency": &budget.Currency, "maximum_minor": &budget.MaximumMinor}) != nil {
			return nil, agent.ErrPaymentInput
		}
		return sessions.GrantPaymentBudget(r.Context(), p, id, budget)
	}))
}

func validSessionKey(value string) bool {
	return len(value) > 0 && len(value) <= 128 && strings.IndexFunc(value, func(r rune) bool {
		return r < '!' || r > '~' || r == ','
	}) == -1
}

func parseSessionUUID(value string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || !strings.EqualFold(value, id.String()) {
		return uuid.Nil, errors.New("invalid UUID")
	}
	return id, nil
}

func decodeAgentID(w http.ResponseWriter, r *http.Request) (uuid.UUID, error) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	invalid := errors.New("invalid agent session JSON")
	if first, err := dec.Token(); err != nil || first != json.Delim('{') {
		return uuid.Nil, invalid
	}
	if key, err := dec.Token(); err != nil || key != "agent_id" {
		return uuid.Nil, invalid
	}
	var value string
	if err := dec.Decode(&value); err != nil {
		return uuid.Nil, invalid
	}
	if last, err := dec.Token(); err != nil || last != json.Delim('}') {
		return uuid.Nil, invalid
	}
	if _, err := dec.Token(); err != io.EOF {
		return uuid.Nil, invalid
	}
	return parseSessionUUID(value)
}

func sessionError(w http.ResponseWriter, requestID string, err error) {
	switch {
	case errors.Is(err, auth.ErrUnauthenticated):
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeAPIError(w, requestID, http.StatusUnauthorized, "UNAUTHENTICATED", "A valid developer credential is required.")
	case errors.Is(err, agent.ErrForbidden):
		writeAPIError(w, requestID, http.StatusForbidden, "FORBIDDEN", "This action requires a controller.")
	case errors.Is(err, agent.ErrNotFound):
		writeAPIError(w, requestID, http.StatusNotFound, "NOT_FOUND", "Agent or session not found.")
	case errors.Is(err, agent.ErrConflict):
		writeAPIError(w, requestID, http.StatusConflict, "SESSION_CONFLICT", "The request conflicts with existing session state.")
	case errors.Is(err, agent.ErrPaymentInput):
		writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_BUDGET", "Supply a currency and positive maximum in minor units.")
	default:
		writeAPIError(w, requestID, http.StatusInternalServerError, "SESSION_ERROR", "The session request could not be completed.")
	}
}

func writeAPIError(w http.ResponseWriter, requestID string, status int, code, message string) {
	writeSessionJSON(w, status, map[string]any{"error": map[string]string{
		"code": code, "message": message, "request_id": requestID,
	}})
}

func writeSessionJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
