package httpapi

import (
	"database/sql"
	"errors"
	"io"
	"net/http"

	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
)

func registerPayments(mux *http.ServeMux, database *sql.DB) {
	payments := agent.Payments{DB: database}
	evaluate := func(reserve bool) http.HandlerFunc {
		return requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
			var key string
			if reserve {
				keys := r.Header.Values("X-Idempotency-Key")
				if len(keys) != 1 || !validSessionKey(keys[0]) {
					writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "A valid idempotency key is required.")
					return
				}
				key = keys[0]
			}
			proposal, err := decodePaymentProposal(http.MaxBytesReader(w, r.Body, 4096))
			if err != nil {
				paymentError(w, requestID, err)
				return
			}
			var decision agent.PaymentDecision
			if reserve {
				decision, err = payments.Authorize(r.Context(), p, proposal, key)
			} else {
				decision, err = payments.Propose(r.Context(), p, proposal)
			}
			if err != nil {
				paymentError(w, requestID, err)
				return
			}
			status := http.StatusOK
			if decision.Decision != "allow" {
				status = http.StatusForbidden
			}
			if decision.ID != nil {
				w.Header().Set("Location", "/v1/payments/decisions/"+decision.ID.String())
			}
			writeSessionJSON(w, status, decision)
		})
	}
	mux.HandleFunc("POST /v1/payments/propose", evaluate(false))
	mux.HandleFunc("POST /v1/payments/authorize", evaluate(true))
	mux.HandleFunc("GET /v1/payments/decisions/{id}", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		id, err := parseSessionUUID(r.PathValue("id"))
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_DECISION_ID", "Expected a payment decision UUID.")
			return
		}
		decision, err := payments.Get(r.Context(), p, id)
		if err != nil {
			paymentError(w, requestID, err)
			return
		}
		writeSessionJSON(w, http.StatusOK, decision)
	}))
}

func decodePaymentProposal(body io.Reader) (agent.PaymentProposal, error) {
	var proposal agent.PaymentProposal
	var intent, session, purchase string
	var approval *string
	err := decodeRequiredObject(body, map[string]any{
		"intent_id": &intent, "approval_id": &approval, "agent_session_id": &session, "logical_purchase_id": &purchase,
		"merchant_id": &proposal.MerchantID, "cart_digest": &proposal.CartDigest,
		"amount_minor": &proposal.AmountMinor, "currency": &proposal.Currency,
	})
	if err != nil {
		return agent.PaymentProposal{}, agent.ErrPaymentInput
	}
	if proposal.IntentID, err = parseSessionUUID(intent); err != nil {
		return agent.PaymentProposal{}, agent.ErrPaymentInput
	}
	if proposal.SessionID, err = parseSessionUUID(session); err != nil {
		return agent.PaymentProposal{}, agent.ErrPaymentInput
	}
	if proposal.LogicalPurchaseID, err = parseSessionUUID(purchase); err != nil {
		return agent.PaymentProposal{}, agent.ErrPaymentInput
	}
	if approval != nil {
		id, err := parseSessionUUID(*approval)
		if err != nil {
			return agent.PaymentProposal{}, agent.ErrPaymentInput
		}
		proposal.ApprovalID = &id
	}
	return proposal, nil
}

func paymentError(w http.ResponseWriter, requestID string, err error) {
	switch {
	case errors.Is(err, agent.ErrForbidden):
		writeAPIError(w, requestID, http.StatusForbidden, "FORBIDDEN", "Payment proposals require a controller.")
	case errors.Is(err, agent.ErrNotFound):
		writeAPIError(w, requestID, http.StatusNotFound, "NOT_FOUND", "Intent or payment decision not found.")
	case errors.Is(err, agent.ErrPaymentInput):
		writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_PAYMENT_PROPOSAL", "Supply valid purchase, intent, session, and pricing fields.")
	case errors.Is(err, agent.ErrPaymentKey):
		writeAPIError(w, requestID, http.StatusConflict, "PAYMENT_KEY_CONFLICT", "The idempotency key already binds a different payment proposal.")
	default:
		writeAPIError(w, requestID, http.StatusInternalServerError, "PAYMENT_DECISION_ERROR", "The payment decision could not be completed.")
	}
}
