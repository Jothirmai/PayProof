package httpapi

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/reconcile"
)

type reconciliationRun struct {
	ID         uuid.UUID         `json:"id"`
	PurchaseID uuid.UUID         `json:"purchase_id"`
	AsOf       time.Time         `json:"as_of"`
	Currency   string            `json:"currency"`
	Provenance map[string]string `json:"provenance"`
	Report     *reconcile.Report `json:"report"`
	FindingIDs map[string]string `json:"finding_ids"`
}

const scopedReconciliationRead = `
	SELECT r.id,r.purchase_id,r.as_of,r.snapshot->'approval'->>'currency',r.provenance,r.report,
	 (SELECT jsonb_object_agg(f.rule_id,f.id::text) FROM payproof_reconciliation_findings f WHERE f.run_id=r.id)
	FROM payproof_reconciliation_runs r
	JOIN at_checkout_bindings b ON b.scope_id=r.scope_id AND b.purchase_id=r.purchase_id
	JOIN at_payment_decisions d ON d.scope_id=b.scope_id AND d.grant_id=b.grant_id
	WHERE r.scope_id=$1 AND (d.controller_id=$2 OR $3)`

func scanReconciliationRun(row *sql.Row) (reconciliationRun, error) {
	var run reconciliationRun
	err := row.Scan(&run.ID, &run.PurchaseID, &run.AsOf, &run.Currency, jsonColumn{&run.Provenance}, jsonColumn{&run.Report}, jsonColumn{&run.FindingIDs})
	return run, err
}

type jsonColumn struct{ target any }

func (column jsonColumn) Scan(src any) error {
	raw, ok := src.([]byte)
	if !ok {
		return errors.New("expected a JSON column")
	}
	return json.Unmarshal(raw, column.target)
}

var errEvidenceKey = errors.New("evidence run idempotency key conflicts")

func evidenceRunError(w http.ResponseWriter, requestID string, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeAPIError(w, requestID, http.StatusNotFound, "NOT_FOUND", "No visible evidence for this reference.")
	case errors.Is(err, errEvidenceKey):
		writeAPIError(w, requestID, http.StatusConflict, "EVIDENCE_KEY_CONFLICT", "The key already binds a different request.")
	default:
		writeAPIError(w, requestID, http.StatusInternalServerError, "EVIDENCE_ERROR", "The evidence operation failed.")
	}
}

func registerReconciliations(mux *http.ServeMux, database *sql.DB) {
	start := requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		keys := r.Header.Values("X-Idempotency-Key")
		var purchase string
		if len(keys) != 1 || !validSessionKey(keys[0]) ||
			decodeRequiredObject(http.MaxBytesReader(w, r.Body, 1024), map[string]any{"purchase_id": &purchase}) != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_REQUEST", "Supply a purchase UUID and an idempotency key.")
			return
		}
		id, err := parseSessionUUID(purchase)
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_REQUEST", "Supply a purchase UUID.")
			return
		}
		run, created, err := collectReconciliation(r, database, p, id, keys[0])
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		w.Header().Set("Location", "/v1/reconciliations/"+run.ID.String())
		writeSessionJSON(w, status, run)
	})
	mux.HandleFunc("POST /v1/reconciliations", start)
	mux.HandleFunc("POST /v1/reconciliation-runs", start)
	mux.HandleFunc("GET /v1/reconciliations/{id}", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		id, err := parseSessionUUID(r.PathValue("id"))
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_REQUEST", "Supply a run UUID.")
			return
		}
		run, err := scanReconciliationRun(database.QueryRowContext(r.Context(), scopedReconciliationRead+` AND r.id=$4`,
			p.Scope, p.ID, canReviewScope(p), id))
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		writeSessionJSON(w, http.StatusOK, run)
	}))
	mux.HandleFunc("GET /v1/findings/{id}", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		id, err := parseSessionUUID(r.PathValue("id"))
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_REQUEST", "Supply a finding UUID.")
			return
		}
		var finding json.RawMessage
		err = database.QueryRowContext(r.Context(), `SELECT f.finding FROM payproof_reconciliation_findings f
			JOIN payproof_reconciliation_runs r ON r.scope_id=f.scope_id AND r.id=f.run_id
			JOIN at_checkout_bindings b ON b.scope_id=r.scope_id AND b.purchase_id=r.purchase_id
			JOIN at_payment_decisions d ON d.scope_id=b.scope_id AND d.grant_id=b.grant_id
			WHERE f.scope_id=$1 AND (d.controller_id=$2 OR $3) AND f.id=$4`, p.Scope, p.ID, canReviewScope(p), id).Scan(&finding)
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		writeSessionJSON(w, http.StatusOK, finding)
	}))
}

func collectReconciliation(r *http.Request, database *sql.DB, p auth.Principal, purchase uuid.UUID, key string) (reconciliationRun, bool, error) {
	ctx := r.Context()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return reconciliationRun{}, false, err
	}
	defer tx.Rollback()
	keyDigest := sha256.Sum256([]byte(key))
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "payproof/reconcile/"+p.ID.String()+"/"+key); err != nil {
		return reconciliationRun{}, false, err
	}
	previous, err := scanReconciliationRun(tx.QueryRowContext(ctx, scopedReconciliationRead+` AND r.principal_id=$2 AND r.request_key_digest=$4`,
		p.Scope, p.ID, canReviewScope(p), keyDigest[:]))
	if err == nil {
		if previous.PurchaseID != purchase {
			return reconciliationRun{}, false, errEvidenceKey
		}
		return previous, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return reconciliationRun{}, false, err
	}
	snapshot, provenance, err := reconcile.CheckoutSnapshot(ctx, tx, p.Scope, p.ID, purchase, canReviewScope(p))
	if err != nil {
		return reconciliationRun{}, false, err
	}
	report, err := reconcile.Evaluate(snapshot)
	if err != nil {
		return reconciliationRun{}, false, err
	}
	run := reconciliationRun{uuid.New(), purchase, snapshot.AsOf, snapshot.Approval.Currency, provenance, report, make(map[string]string)}
	if _, err := tx.ExecContext(ctx, `INSERT INTO payproof_reconciliation_runs
		(scope_id,id,purchase_id,principal_id,request_key_digest,as_of,snapshot,provenance,report)
		VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,$9::jsonb)`, p.Scope, run.ID, purchase, p.ID, keyDigest[:],
		run.AsOf, snapshot, provenance, report); err != nil {
		return reconciliationRun{}, false, err
	}
	for _, finding := range report.Findings {
		id := uuid.New()
		if _, err := tx.ExecContext(ctx, `INSERT INTO payproof_reconciliation_findings(scope_id,id,run_id,rule_id,finding)
			VALUES ($1,$2,$3,$4,$5::jsonb)`, p.Scope, id, run.ID, finding.RuleID, finding); err != nil {
			return reconciliationRun{}, false, err
		}
		run.FindingIDs[finding.RuleID] = id.String()
	}
	return run, true, tx.Commit()
}
