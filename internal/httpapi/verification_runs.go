package httpapi

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
)

type verificationRun struct {
	ID         uuid.UUID          `json:"id"`
	Status     string             `json:"status"`
	Origin     string             `json:"origin"`
	ObservedAt time.Time          `json:"observed_at"`
	Result     verificationResult `json:"result"`
}

func registerVerificationRuns(mux *http.ServeMux, database *sql.DB) {
	mux.HandleFunc("POST /v1/verification-runs", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		if p.Role != auth.Controller && !canReviewScope(p) {
			writeAPIError(w, requestID, http.StatusForbidden, "FORBIDDEN", "Verification requires a workspace reviewer or controller.")
			return
		}
		var input struct {
			Scenario string `json:"scenario"`
			Seed     int64  `json:"seed"`
			Limit    int    `json:"max_schedules"`
		}
		keys := r.Header.Values("X-Idempotency-Key")
		if len(keys) != 1 || !validSessionKey(keys[0]) || decodeRequiredObject(http.MaxBytesReader(w, r.Body, 1024),
			map[string]any{"scenario": &input.Scenario, "seed": &input.Seed, "max_schedules": &input.Limit}) != nil ||
			!validVerificationMode(input.Scenario) || input.Limit < 1 || input.Limit > 500 {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_VERIFICATION", "Supply an allowlisted scenario, an integer seed, 1 to 500 schedules, and an idempotency key.")
			return
		}
		ctx := r.Context()
		result, err := runVerification(ctx, input.Scenario, input.Seed, input.Limit)
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		raw, err := json.Marshal(input)
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		keyDigest, payloadDigest := sha256.Sum256([]byte(keys[0])), sha256.Sum256(raw)
		id := uuid.New()
		insert, err := database.ExecContext(ctx, `INSERT INTO payproof_verification_runs(scope_id,id,principal_id,request_key_digest,request_digest,result)
			VALUES ($1,$2,$3,$4,$5,$6::jsonb) ON CONFLICT (scope_id,principal_id,request_key_digest) DO NOTHING`,
			p.Scope, id, p.ID, keyDigest[:], payloadDigest[:], result)
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		var run verificationRun
		var stored []byte
		err = database.QueryRowContext(ctx, `SELECT id,observed_at,result,request_digest FROM payproof_verification_runs
			WHERE scope_id=$1 AND principal_id=$2 AND request_key_digest=$3`, p.Scope, p.ID, keyDigest[:]).
			Scan(&run.ID, &run.ObservedAt, jsonColumn{&run.Result}, &stored)
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		if !bytes.Equal(stored, payloadDigest[:]) {
			evidenceRunError(w, requestID, errEvidenceKey)
			return
		}
		status := http.StatusOK
		if rows, _ := insert.RowsAffected(); rows == 1 {
			status = http.StatusCreated
		}
		run.Status, run.Origin = "completed", "local_simulation"
		w.Header().Set("Location", "/v1/verification-runs/"+run.ID.String())
		writeSessionJSON(w, status, run)
	}))
	mux.HandleFunc("GET /v1/verification-runs/{id}", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		id, err := parseSessionUUID(r.PathValue("id"))
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_VERIFICATION", "Supply a verification run UUID.")
			return
		}
		run := verificationRun{ID: id, Status: "completed", Origin: "local_simulation"}
		err = database.QueryRowContext(r.Context(), `SELECT observed_at,result FROM payproof_verification_runs
			WHERE scope_id=$1 AND (principal_id=$2 OR $3) AND id=$4`, p.Scope, p.ID, canReviewScope(p), id).
			Scan(&run.ObservedAt, jsonColumn{&run.Result})
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		writeSessionJSON(w, http.StatusOK, run)
	}))
}
