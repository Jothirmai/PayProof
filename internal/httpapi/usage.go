package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
)

var errUsageLimit = errors.New("purchase usage evidence limit reached")

func registerUsage(mux *http.ServeMux, database *sql.DB) {
	mux.HandleFunc("POST /v1/purchases/{id}/usage-observations", requireAgentIdentity(database, func(w http.ResponseWriter, r *http.Request, p auth.Principal, requestID string) {
		var plane string
		switch p.Role {
		case auth.BillingObserver:
			plane = "billing"
		case auth.DeliveryObserver:
			plane = "delivery"
		default:
			writeAPIError(w, requestID, http.StatusForbidden, "FORBIDDEN", "Usage evidence requires a dedicated observer credential.")
			return
		}
		purchase, purchaseErr := parseSessionUUID(r.PathValue("id"))
		var serviceID string
		var units *int64
		if purchaseErr != nil || decodeRequiredObject(http.MaxBytesReader(w, r.Body, 1024), map[string]any{"service_request_id": &serviceID, "units": &units}) != nil || units == nil || *units < 0 {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_USAGE", "Supply purchase and service request UUIDs and a nonnegative unit count.")
			return
		}
		service, err := parseSessionUUID(serviceID)
		if err != nil {
			writeAPIError(w, requestID, http.StatusBadRequest, "INVALID_USAGE", "Supply a service request UUID.")
			return
		}
		created, err := recordUsage(r.Context(), database, p, purchase, service, plane, *units)
		if errors.Is(err, errUsageLimit) {
			writeAPIError(w, requestID, http.StatusTooManyRequests, "USAGE_LIMIT", "This purchase reached its usage evidence limit.")
			return
		}
		if err != nil {
			evidenceRunError(w, requestID, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeSessionJSON(w, status, map[string]any{"purchase_id": purchase, "service_request_id": service, "plane": plane, "units": *units})
	}))
}

func recordUsage(ctx context.Context, database *sql.DB, p auth.Principal, purchase, service uuid.UUID, plane string, units int64) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "payproof/usage/"+purchase.String()); err != nil {
		return false, err
	}
	var visible bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM at_checkout_bindings b
		JOIN at_principals p ON p.scope_id=b.scope_id AND p.id=$3 AND p.role=$4 AND p.disabled_at IS NULL
		WHERE b.scope_id=$1 AND b.purchase_id=$2)`, p.Scope, purchase, p.ID, p.Role).Scan(&visible)
	if err != nil {
		return false, err
	}
	if !visible {
		return false, sql.ErrNoRows
	}
	var saved int64
	var writer uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT units,principal_id FROM payproof_usage_observations
		WHERE scope_id=$1 AND purchase_id=$2 AND request_id=$3 AND plane=$4`, p.Scope, purchase, service, plane).Scan(&saved, &writer)
	if err == nil {
		if saved != units || writer != p.ID {
			return false, errEvidenceKey
		}
		return false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var capacity bool
	err = tx.QueryRowContext(ctx, `SELECT count(DISTINCT request_id)<1000 OR COALESCE(bool_or(request_id=$3),false)
		FROM payproof_usage_observations WHERE scope_id=$1 AND purchase_id=$2`, p.Scope, purchase, service).Scan(&capacity)
	if err != nil {
		return false, err
	}
	if !capacity {
		return false, errUsageLimit
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO payproof_usage_observations(scope_id,purchase_id,request_id,principal_id,plane,units)
		VALUES ($1,$2,$3,$4,$5,$6)`, p.Scope, purchase, service, p.ID, plane, units); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
