package httpapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
)

func registerIntents(mux *http.ServeMux, database *sql.DB) {
	intents := agent.Intents{DB: database}
	mux.HandleFunc("POST /v1/intents", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		keys := r.Header.Values("X-Idempotency-Key")
		if len(keys) != 1 || !validSessionKey(keys[0]) {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "A valid idempotency key is required.")
			return
		}
		request, err := decodeIntentRequest(http.MaxBytesReader(w, r.Body, 8192))
		if err != nil {
			intentError(w, requestID, err)
			return
		}
		snapshot, created, err := intents.Create(r.Context(), p, request, keys[0])
		if err != nil {
			intentError(w, requestID, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		w.Header().Set("Location", "/v1/intents/"+snapshot.ID.String())
		writeSessionJSON(w, status, snapshot)
	}))

	mux.HandleFunc("GET /v1/intents/{id}", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		id, err := parseSessionUUID(r.PathValue("id"))
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_INTENT_ID", "Expected an intent UUID.")
			return
		}
		snapshot, err := intents.Get(r.Context(), p, id)
		if err != nil {
			intentError(w, requestID, err)
			return
		}
		writeSessionJSON(w, http.StatusOK, snapshot)
	}))
}

func decodeIntentRequest(body io.Reader) (agent.IntentRequest, error) {
	var request agent.IntentRequest
	var session string
	var lines []json.RawMessage
	if err := decodeRequiredObject(body, map[string]any{
		"session_id": &session, "merchant_id": &request.MerchantID,
		"max_total_minor": &request.MaxTotalMinor, "lines": &lines,
	}); err != nil {
		return agent.IntentRequest{}, err
	}
	id, err := parseSessionUUID(session)
	if err != nil || len(lines) < 1 || len(lines) > 25 {
		return agent.IntentRequest{}, agent.ErrIntentInput
	}
	request.SessionID = id
	request.Lines = make([]agent.RequestedLine, len(lines))
	for i, raw := range lines {
		line := &request.Lines[i]
		if err := decodeRequiredObject(bytes.NewReader(raw), map[string]any{
			"item_id": &line.ItemID, "quantity": &line.Quantity,
		}); err != nil {
			return agent.IntentRequest{}, err
		}
	}
	return request, nil
}

// decodeRequiredObject consumes one record with exactly the given field names.
// Removing a field once read also rejects duplicate JSON members.
func decodeRequiredObject(body io.Reader, fields map[string]any) error {
	decoder := json.NewDecoder(body)
	if first, err := decoder.Token(); err != nil || first != json.Delim('{') {
		return agent.ErrIntentInput
	}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return agent.ErrIntentInput
		}
		destination, ok := fields[key]
		if !ok || decoder.Decode(destination) != nil {
			return agent.ErrIntentInput
		}
		delete(fields, key)
	}
	if final, err := decoder.Token(); err != nil || final != json.Delim('}') || len(fields) != 0 {
		return agent.ErrIntentInput
	}
	if _, err := decoder.Token(); err != io.EOF {
		return agent.ErrIntentInput
	}
	return nil
}

func intentError(w http.ResponseWriter, requestID string, err error) {
	switch {
	case errors.Is(err, agent.ErrForbidden):
		writeAPIError(w, requestID, http.StatusForbidden, "FORBIDDEN", "Intent creation requires a controller.")
	case errors.Is(err, agent.ErrIntentInput):
		writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_INTENT", "Expected a session UUID, seller, positive ceiling and valid item quantities.")
	case errors.Is(err, agent.ErrNotFound):
		writeAPIError(w, requestID, http.StatusNotFound, "NOT_FOUND", "Intent or session not found.")
	case errors.Is(err, agent.ErrCatalog):
		writeAPIError(w, requestID, http.StatusUnprocessableEntity, "CATALOG_UNAVAILABLE", "The requested seller or items are unavailable.")
	case errors.Is(err, agent.ErrIntentAmount):
		writeAPIError(w, requestID, http.StatusUnprocessableEntity, "AMOUNT_LIMIT_EXCEEDED", "The priced cart exceeds the ceiling or supported range.")
	case errors.Is(err, agent.ErrIntentSession):
		writeAPIError(w, requestID, http.StatusConflict, "SESSION_INACTIVE", "Intent creation requires an active session.")
	case errors.Is(err, agent.ErrIntentKey):
		writeAPIError(w, requestID, http.StatusConflict, "INTENT_CONFLICT", "The idempotency key already binds a different intent request.")
	default:
		writeAPIError(w, requestID, http.StatusInternalServerError, "INTENT_ERROR", "The intent request could not be completed.")
	}
}
