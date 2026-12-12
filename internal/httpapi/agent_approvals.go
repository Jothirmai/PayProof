package httpapi

import (
	"database/sql"
	"errors"
	"net/http"

	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
)

func registerApprovals(mux *http.ServeMux, database *sql.DB) {
	approvals := agent.Approvals{DB: database}
	grant := func(reusable bool) http.HandlerFunc {
		return requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
			id, err := parseSessionUUID(r.PathValue("id"))
			if err != nil {
				writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_INTENT_ID", "Expected an intent UUID.")
				return
			}
			keys := r.Header.Values("X-Idempotency-Key")
			if len(keys) != 1 || !validSessionKey(keys[0]) {
				writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "A valid idempotency key is required.")
				return
			}
			var digest string
			maximumUses := 1
			fields := map[string]any{"digest": &digest}
			if reusable {
				fields["maximum_uses"] = &maximumUses
			}
			if err := decodeRequiredObject(http.MaxBytesReader(w, r.Body, 512), fields); err != nil {
				approvalError(w, requestID, agent.ErrApprovalDigest)
				return
			}
			approval, created, err := approvals.GrantWithUseLimit(r.Context(), p, id, digest, keys[0], maximumUses)
			if err != nil {
				approvalError(w, requestID, err)
				return
			}
			status := http.StatusOK
			if created {
				status = http.StatusCreated
			}
			w.Header().Set("Location", "/v1/intents/"+id.String()+"/approvals/"+approval.ID.String())
			writeSessionJSON(w, status, approval)
		})
	}
	mux.HandleFunc("POST /v1/intents/{id}/approvals", grant(false))
	mux.HandleFunc("POST /v1/intents/{id}/approve", grant(false))
	mux.HandleFunc("POST /v1/intents/{id}/reusable-approval", grant(true))

	approvalHandler := func(revoke bool) http.HandlerFunc {
		return requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
			intentID, intentErr := parseSessionUUID(r.PathValue("id"))
			approvalID, approvalErr := parseSessionUUID(r.PathValue("approval_id"))
			if intentErr != nil || approvalErr != nil {
				writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_APPROVAL_ID", "Expected intent and approval UUIDs.")
				return
			}
			var result agent.Approval
			var err error
			if revoke {
				if r.ContentLength != 0 {
					writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_APPROVAL_REQUEST", "Revocation accepts an empty request body.")
					return
				}
				result, err = approvals.Revoke(r.Context(), p, intentID, approvalID)
			} else {
				result, err = approvals.Get(r.Context(), p, intentID, approvalID)
			}
			if err != nil {
				approvalError(w, requestID, err)
				return
			}
			writeSessionJSON(w, http.StatusOK, result)
		})
	}
	mux.HandleFunc("GET /v1/intents/{id}/approvals/{approval_id}", approvalHandler(false))
	mux.HandleFunc("POST /v1/intents/{id}/approvals/{approval_id}/revoke", approvalHandler(true))
}

func approvalError(w http.ResponseWriter, requestID string, err error) {
	switch {
	case errors.Is(err, agent.ErrForbidden):
		writeAPIError(w, requestID, http.StatusForbidden, "FORBIDDEN", "This action requires an approver.")
	case errors.Is(err, agent.ErrNotFound):
		writeAPIError(w, requestID, http.StatusNotFound, "NOT_FOUND", "Intent or approval not found.")
	case errors.Is(err, agent.ErrApprovalDigest):
		writeAPIError(w, requestID, http.StatusBadRequest, "APPROVAL_DIGEST_MISMATCH", "Supply the exact digest of the reviewed intent.")
	case errors.Is(err, agent.ErrApprovalConflict):
		writeAPIError(w, requestID, http.StatusConflict, "APPROVAL_CONFLICT", "The intent or idempotency key already has an approval.")
	case errors.Is(err, agent.ErrApprovalInactive):
		writeAPIError(w, requestID, http.StatusConflict, "APPROVAL_INACTIVE", "The reviewer or intent is inactive.")
	case errors.Is(err, agent.ErrApprovalStale):
		writeAPIError(w, requestID, http.StatusConflict, "STALE_TERMS", "Review a new intent with the current catalog terms.")
	default:
		writeAPIError(w, requestID, http.StatusInternalServerError, "APPROVAL_ERROR", "The approval request could not be completed.")
	}
}
