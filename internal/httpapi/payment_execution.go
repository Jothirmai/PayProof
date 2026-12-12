package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
)

type paymentExecutor func(context.Context, auth.Principal, uuid.UUID, string) (provider.PaymentSnapshot, error)

func registerPaymentExecution(mux *http.ServeMux, database *sql.DB, execute paymentExecutor) {
	mux.HandleFunc("POST /v1/payments/execute", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		if p.Role != auth.Controller {
			writeAPIError(w, requestID, http.StatusForbidden, "FORBIDDEN", "Execution requires a controller.")
			return
		}
		if execute == nil {
			writeAPIError(w, requestID, http.StatusServiceUnavailable, "EXECUTION_DISABLED", "This server has no sandbox executor configured.")
			return
		}
		keys := r.Header.Values("X-Idempotency-Key")
		var grant, operation string
		if len(keys) != 1 || !validSessionKey(keys[0]) || decodeRequiredObject(http.MaxBytesReader(w, r.Body, 1024),
			map[string]any{"grant_id": &grant, "operation": &operation}) != nil ||
			(operation != "create" && operation != "confirm" && operation != "capture") {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_EXECUTION", "Supply a grant, operation, and idempotency key.")
			return
		}
		grantID, err := parseSessionUUID(grant)
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_EXECUTION", "Supply a grant UUID.")
			return
		}
		ctx := r.Context()
		key := sha256.Sum256([]byte(keys[0]))
		_, err = database.ExecContext(ctx, `INSERT INTO payproof_execution_requests(scope_id,controller_id,request_key_digest,grant_id,operation)
			SELECT scope_id,controller_id,$3,grant_id,$5 FROM at_payment_decisions
			WHERE scope_id=$1 AND controller_id=$2 AND grant_id=$4 AND decision='allow'
			ON CONFLICT (scope_id,controller_id,request_key_digest) DO NOTHING`, p.Scope, p.ID, key[:], grantID, operation)
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		var bound uuid.UUID
		var boundOperation string
		err = database.QueryRowContext(ctx, `SELECT grant_id,operation FROM payproof_execution_requests
			WHERE scope_id=$1 AND controller_id=$2 AND request_key_digest=$3`, p.Scope, p.ID, key[:]).Scan(&bound, &boundOperation)
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		if bound != grantID || boundOperation != operation {
			evidenceRunError(w, requestID, errEvidenceKey)
			return
		}
		result, err := execute(ctx, p, grantID, operation)
		switch {
		case errors.Is(err, db.ErrPayProofGrant), errors.Is(err, db.ErrApprovalRevoked):
			writeAPIError(w, requestID, http.StatusForbidden, "GRANT_INACTIVE", "The grant cannot execute this operation.")
		case errors.Is(err, db.ErrPaymentOutcomeUnknown):
			writeAPIError(w, requestID, http.StatusAccepted, "OUTCOME_UNKNOWN", "Retain the grant and resolve the existing payment outcome.")
		case errors.Is(err, db.ErrQuoteMismatch):
			writeAPIError(w, requestID, http.StatusConflict, "CHECKOUT_STATE_CONFLICT", "Checkout is not ready for this operation.")
		case err != nil:
			writeAPIError(w, requestID, http.StatusBadGateway, "EXECUTION_UNRESOLVED", "The sandbox operation could not be resolved.")
		default:
			writeSessionJSON(w, http.StatusOK, result)
		}
	}))
}
