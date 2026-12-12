package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/scheduler"
	"intentguard.ai/internal/telemetry"
)

type dashboardDecision struct {
	ID       uuid.UUID  `json:"id"`
	IntentID uuid.UUID  `json:"intent_id"`
	Purchase *uuid.UUID `json:"purchase_id,omitempty"`
	Merchant string     `json:"merchant"`
	Currency string     `json:"currency"`
	Amount   int64      `json:"amount"`
	Decision string     `json:"decision"`
	Reason   string     `json:"reason"`
	At       time.Time  `json:"at"`
}

type dashboardEvent struct {
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail"`
}

func registerDashboard(mux *http.ServeMux, database *sql.DB) {
	mux.HandleFunc("GET /v1/dashboard/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		writeSessionJSON(w, http.StatusOK, map[string]bool{"workspace": database != nil})
	})
	mux.HandleFunc("GET /v1/dashboard/verification", dashboardVerification)
	if database == nil {
		return
	}
	mux.HandleFunc("GET /v1/dashboard/decisions", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		rows, err := database.QueryContext(r.Context(), `
			SELECT d.id, d.intent_id, b.purchase_id, i.terms->>'merchant_id', i.terms->>'currency',
			       (i.terms->>'amount_minor')::bigint, d.decision, d.reason_code, d.decided_at
			FROM at_payment_decisions d JOIN at_intent_snapshots i ON i.scope_id=d.scope_id AND i.id=d.intent_id
			LEFT JOIN at_checkout_bindings b ON b.scope_id=d.scope_id AND b.grant_id=d.grant_id
			WHERE d.scope_id=$1 AND (d.controller_id=$2 OR $3)
			ORDER BY d.decided_at DESC, d.id DESC LIMIT 50`, p.Scope, p.ID, canReviewScope(p))
		if err != nil {
			dashboardDataError(w, requestID)
			return
		}
		defer rows.Close()
		decisions := make([]dashboardDecision, 0)
		for rows.Next() {
			var d dashboardDecision
			if err := rows.Scan(&d.ID, &d.IntentID, &d.Purchase, &d.Merchant, &d.Currency, &d.Amount, &d.Decision, &d.Reason, &d.At); err != nil {
				dashboardDataError(w, requestID)
				return
			}
			decisions = append(decisions, d)
		}
		if rows.Err() != nil {
			dashboardDataError(w, requestID)
			return
		}
		writeSessionJSON(w, http.StatusOK, struct {
			Decisions []dashboardDecision `json:"decisions"`
		}{decisions})
	}))
	timeline := func(byPurchase bool) http.HandlerFunc {
		return requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
			id, err := parseSessionUUID(r.PathValue("id"))
			if err != nil {
				writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_INTENT", "Enter a valid intent ID.")
				return
			}
			rows, err := database.QueryContext(r.Context(), `
			WITH visible AS (
			   SELECT i.scope_id, i.id, i.session_id FROM at_intent_snapshots i
			   WHERE i.scope_id=$1 AND (i.controller_id=$3 OR $4)
			     AND CASE WHEN NOT $5 THEN i.id=$2 ELSE EXISTS (
			         SELECT 1 FROM at_payment_decisions d JOIN at_checkout_bindings b ON b.scope_id=d.scope_id AND b.grant_id=d.grant_id
			         WHERE d.scope_id=i.scope_id AND d.intent_id=i.id AND b.purchase_id=$2) END
			), checkout AS (
			   SELECT b.purchase_id,b.request_key FROM at_checkout_bindings b
			   JOIN at_payment_decisions d ON d.scope_id=b.scope_id AND d.grant_id=b.grant_id
			   JOIN visible i ON i.scope_id=d.scope_id AND i.id=d.intent_id
			   WHERE NOT $5 OR b.purchase_id=$2
			), events AS (
			   SELECT s.observed_at AS at, s.event_type AS kind, ''::text AS detail
			   FROM at_session_audit s JOIN visible i ON i.scope_id=s.scope_id AND i.session_id=s.session_id
			   UNION ALL
			   SELECT a.granted_at,'approval.granted',a.id::text
			   FROM at_approval_bindings a JOIN visible i ON i.scope_id=a.scope_id AND i.id=a.intent_id
			   UNION ALL
			   SELECT r.revoked_at,'approval.revoked',a.id::text
			   FROM at_approval_revocations r JOIN at_approval_bindings a ON a.scope_id=r.scope_id AND a.id=r.approval_id
			   JOIN visible i ON i.scope_id=a.scope_id AND i.id=a.intent_id
			   UNION ALL
			   SELECT d.decided_at,'decision.' || d.decision,d.reason_code
			   FROM at_payment_decisions d JOIN visible i ON i.scope_id=d.scope_id AND i.id=d.intent_id
			   UNION ALL
			   SELECT t.observed_at,'tool.' || t.tool_name,t.status || ' · ' || m.model_origin
			   FROM at_tool_audit t JOIN at_model_runs m ON m.scope_id=t.scope_id AND m.session_id=t.session_id AND m.id=t.run_id
			   JOIN visible i ON i.scope_id=m.scope_id AND i.id=m.intent_id WHERE t.phase='completed'
			   UNION ALL
			   SELECT r.creation_claimed_at,'checkout.creation_claimed','Durable checkout request'
			   FROM payment_requests r JOIN checkout c USING(request_key) WHERE r.creation_claimed_at IS NOT NULL
			   UNION ALL
			   SELECT j.recorded_at,'dispatch.' || j.operation || '.' || j.phase,'Provider transport journal'
			   FROM checkout c JOIN approved_payment_dispatches d USING(purchase_id)
			   JOIN payment_dispatch_expiry_journal j ON j.request_key=d.request_key AND j.purchase_id=d.purchase_id
			   AND j.payment_id=d.payment_id AND j.operation=d.operation
			   WHERE j.phase IN ('transport_gate','provider_confirmed','outcome_uncertain','blocked')
			   UNION ALL
			   SELECT e.consumed_at,'capture.recorded',e.amount_minor::text || ' ' || upper(e.currency) || ' minor units'
			   FROM single_use_capture_consumption e JOIN checkout c USING(purchase_id)
			   UNION ALL
			   SELECT e.granted_at,'entitlement.granted','Local merchant entitlement'
			   FROM local_entitlements e JOIN checkout c USING(purchase_id)
			   UNION ALL
			   SELECT e.reversed_at,'entitlement.reversed','Local merchant entitlement reversal'
			   FROM local_entitlements e JOIN checkout c USING(purchase_id) WHERE e.reversed_at IS NOT NULL
			)
			SELECT at,kind,detail FROM events ORDER BY at DESC,kind,detail LIMIT 100`, p.Scope, id, p.ID, canReviewScope(p), byPurchase)
			if err != nil {
				dashboardDataError(w, requestID)
				return
			}
			defer rows.Close()
			events := make([]dashboardEvent, 0)
			for rows.Next() {
				var event dashboardEvent
				if err := rows.Scan(&event.At, &event.Kind, &event.Detail); err != nil {
					dashboardDataError(w, requestID)
					return
				}
				events = append(events, event)
			}
			if rows.Err() != nil {
				dashboardDataError(w, requestID)
				return
			}
			if len(events) == 0 {
				writeAPIError(w, requestID, http.StatusNotFound, "NOT_FOUND", "No visible events for this intent.")
				return
			}
			writeSessionJSON(w, http.StatusOK, struct {
				Events []dashboardEvent `json:"events"`
			}{events})
		})
	}
	mux.HandleFunc("GET /v1/dashboard/intents/{id}/timeline", timeline(false))
	mux.HandleFunc("GET /v1/audit/{id}", timeline(false))
	mux.HandleFunc("GET /v1/purchases/{id}/trace", timeline(true))
}

func canReviewScope(p auth.Principal) bool {
	return p.Role == auth.Auditor || p.Role == auth.Approver
}

func dashboardDataError(w http.ResponseWriter, requestID string) {
	writeAPIError(w, requestID, http.StatusInternalServerError, "DASHBOARD_UNAVAILABLE", "Could not read workspace data.")
}

func dashboardVerification(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	if !validVerificationMode(mode) {
		http.Error(w, "Select control, fault, race-control, or race.", http.StatusBadRequest)
		return
	}
	response, err := runVerification(r.Context(), mode, 42, 500)
	if err != nil {
		http.Error(w, "Verification failed to run.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeSessionJSON(w, http.StatusOK, response)
}

func validVerificationMode(mode string) bool {
	return mode == "control" || mode == "fault" || mode == "race-control" || mode == "race"
}

type verificationResult struct {
	Seed       int64                             `json:"seed"`
	Schedules  int                               `json:"schedules"`
	Failures   int                               `json:"failures"`
	Schedule   []scheduler.FulfillmentTransition `json:"schedule"`
	Witness    *scheduler.Counterexample         `json:"witness,omitempty"`
	Regression string                            `json:"regression,omitempty"`
}

func runVerification(ctx context.Context, mode string, seed int64, limit int) (verificationResult, error) {
	ctx, span := telemetry.Start(ctx, "intentguard.verify")
	defer span.End()
	model := scheduler.FulfillmentModel{LoseReceipt: mode == "fault", UnsafeReadThenWrite: mode == "race"}
	scenario := model.Scenario()
	if mode == "race" || mode == "race-control" {
		scenario = model.ConcurrentScenario()
	}
	runs, err := scheduler.NewScheduler(limit, 1, seed).ExploreContext(ctx, scenario)
	if err != nil {
		return verificationResult{}, err
	}
	if len(runs) == 0 {
		return verificationResult{}, errors.New("no complete verification schedules")
	}
	response := verificationResult{Seed: seed, Schedules: len(runs)}
	selected := runs[0]
	for _, run := range runs {
		if run.Trace.FailureFingerprint != "" {
			if response.Failures == 0 {
				selected = run
			}
			response.Failures++
		}
	}
	if response.Failures > 0 {
		witness, err := model.Minimize(selected)
		if err != nil {
			return verificationResult{}, err
		}
		response.Witness = &witness
		regression, err := scheduler.FulfillmentRegression(witness.Steps, witness.Model)
		if err != nil {
			return verificationResult{}, err
		}
		response.Regression = string(regression)
	}
	response.Schedule, _, err = model.Replay(selected.Schedule)
	return response, err
}
