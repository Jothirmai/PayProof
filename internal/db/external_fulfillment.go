package db

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type FulfillmentAdapter interface {
	FulfillmentObserver
	Apply(context.Context, string, string, string) error
}

func (d *DB) EnableExternalFulfillment(ctx context.Context, purchase string) error {
	return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var id string
		selected := tx.Raw(`
            SELECT p.id FROM purchases p JOIN approved_quotes q ON p.id=q.purchase_id
            WHERE p.id=? AND p.state='pending' AND EXISTS (SELECT 1 FROM pg_class
               WHERE oid='external_fulfillment_targets'::regclass AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user))
            FOR UPDATE OF p
        `, purchase).Scan(&id)
		if selected.Error != nil {
			return selected.Error
		}
		if selected.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		return tx.Exec("INSERT INTO external_fulfillment_targets(purchase_id) VALUES (?) ON CONFLICT DO NOTHING", id).Error
	})
}

func enqueueExternalFulfillment(tx *gorm.DB, purchase, operation string) error {
	if operation == "reverse" {
		var restored bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM external_fulfillment_jobs WHERE purchase_id=? AND operation='restore')`, purchase).Scan(&restored).Error; err != nil {
			return err
		}
		if restored {
			operation = "revoke_restored"
		}
	}
	return tx.Exec(`
        INSERT INTO external_fulfillment_jobs(effect_key,purchase_id,operation)
        SELECT 'fulfillment:' || CAST(? AS text) || ':' || CAST(purchase_id AS text),purchase_id,?
        FROM external_fulfillment_targets WHERE purchase_id=? ON CONFLICT DO NOTHING
    `, operation, operation, purchase).Error
}

func (d *DB) ProcessExternalFulfillment(ctx context.Context, adapter FulfillmentAdapter) (bool, error) {
	return d.processExternalFulfillment(ctx, adapter, nil)
}

func (d *DB) processExternalFulfillment(ctx context.Context, adapter FulfillmentAdapter, boundary func(string) error) (bool, error) {
	processed := false
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job struct {
			EffectKey, PurchaseID, Operation, State string
			Attempts                                int
			RecoveryDeadlineAt                      time.Time
			DestinationVerifiedAt                   *time.Time
		}
		selected := tx.Raw(`
            SELECT j.effect_key,j.purchase_id,j.operation,j.attempts,j.state,j.recovery_deadline_at,
                COALESCE(j.destination_verified_at,historical.verified_at) AS destination_verified_at
            FROM external_fulfillment_jobs j
            LEFT JOIN LATERAL (SELECT min(o.observed_at) AS verified_at FROM external_fulfillment_observations o
                WHERE j.operation='grant' AND j.state='failed' AND o.effect_key=j.effect_key
                AND o.status='matched' AND o.destination_applied AND o.destination_active) historical ON true
			WHERE (j.state IN ('queued','completed') OR (j.state='failed' AND j.operation='grant'
                AND COALESCE(j.destination_verified_at,historical.verified_at) IS NOT NULL
				AND EXISTS (SELECT 1 FROM external_fulfillment_jobs r WHERE r.purchase_id=j.purchase_id
					AND r.operation='restore' AND r.state='queued' AND r.recovery_deadline_at>clock_timestamp())))
			  AND j.next_attempt_at<=clock_timestamp()
              AND (j.operation<>'reverse' OR NOT EXISTS (SELECT 1 FROM external_fulfillment_jobs r
                    WHERE r.purchase_id=j.purchase_id AND r.operation='restore' AND r.state IN ('queued','completed')))
              AND (j.state='completed' OR j.recovery_deadline_at<=clock_timestamp() OR j.operation IN ('reverse','revoke_restored','restore') OR EXISTS(
                    SELECT 1 FROM active_local_entitlements WHERE purchase_id=j.purchase_id
                  ) OR EXISTS(
                    SELECT 1 FROM local_entitlements WHERE purchase_id=j.purchase_id AND reversed_at IS NOT NULL
                  ))
            ORDER BY j.next_attempt_at,j.effect_key LIMIT 1 FOR UPDATE OF j SKIP LOCKED
        `).Scan(&job)
		if selected.Error != nil || selected.RowsAffected == 0 {
			return selected.Error
		}
		var purchaseID string
		locked := tx.Raw("SELECT id FROM purchases WHERE id=? FOR UPDATE", job.PurchaseID).Scan(&purchaseID)
		if locked.Error != nil {
			return locked.Error
		}
		if locked.RowsAffected != 1 {
			return fmt.Errorf("fulfillment purchase disappeared")
		}
		var eligibility struct{ Active, Reversed, Restoring bool }
		if job.Operation == "grant" {
			var authorized bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM post_capture_fulfillment_authorizations a
				JOIN verified_fulfillment_capture_evidence c USING(purchase_id) WHERE a.purchase_id=?)`, job.PurchaseID).Scan(&authorized).Error; err != nil {
				return err
			}
			if !authorized || job.EffectKey != "fulfillment:grant:"+job.PurchaseID {
				if err := tx.Exec(`UPDATE external_fulfillment_jobs SET state='failed',recovery_reason='fulfillment_authorization_missing'
					WHERE effect_key=?`, job.EffectKey).Error; err != nil {
					return err
				}
				processed = true
				return nil
			}
			if err := tx.Raw(`
                SELECT EXISTS(SELECT 1 FROM active_local_entitlements WHERE purchase_id=?) AS active,
					EXISTS(SELECT 1 FROM local_entitlements WHERE purchase_id=? AND reversed_at IS NOT NULL) AS reversed,
					EXISTS(SELECT 1 FROM external_fulfillment_jobs r JOIN external_fulfillment_jobs prior USING(purchase_id)
						WHERE r.purchase_id=? AND r.operation='restore' AND r.state='queued' AND r.recovery_deadline_at>clock_timestamp()
						AND prior.operation='reverse' AND prior.state='completed' AND prior.destination_verified_at IS NOT NULL) AS restoring
			`, job.PurchaseID, job.PurchaseID, job.PurchaseID).Scan(&eligibility).Error; err != nil {
				return err
			}
		}
		state, reason := "queued", "destination_effect_missing"
		if job.Operation == "restore" {
			var superseded bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM external_fulfillment_jobs WHERE purchase_id=? AND operation='revoke_restored')`, job.PurchaseID).Scan(&superseded).Error; err != nil {
				return err
			}
			if superseded {
				processed = true
				return tx.Exec(`UPDATE external_fulfillment_jobs SET state=CASE WHEN state='completed' THEN state ELSE 'suppressed' END,
					next_attempt_at='infinity',recovery_reason='superseded_by_verified_reversal' WHERE effect_key=?`, job.EffectKey).Error
			}
		}
		reversal := job.Operation == "reverse" || job.Operation == "revoke_restored"
		remote, remoteErr := adapter.Observe(ctx, job.EffectKey, job.PurchaseID, job.Operation)
		matches := func() bool {
			if remoteErr != nil || !remote.Applied {
				return false
			}
			if reversal {
				return remote.Reversed && !remote.Active
			}
			if job.Operation == "restore" {
				return remote.Granted && remote.Active && !remote.Reversed
			}
			return remote.Granted && (remote.Active || (remote.Reversed &&
				(!eligibility.Active || (job.DestinationVerifiedAt != nil && eligibility.Restoring))))
		}
		var now time.Time
		if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
			return err
		}
		expired := !now.Before(job.RecoveryDeadlineAt)
		if job.State == "completed" && !matches() {
			if err := insertFulfillmentObservation(tx, job.EffectKey, "needs_review", "completed_destination_mismatch", remote, remoteErr); err != nil {
				return err
			}
		}
		dispatched := false
		if matches() {
			state = "completed"
		} else if job.State == "queued" && job.Operation == "grant" && eligibility.Reversed && remoteErr == nil && !remote.Applied {
			state, reason = "suppressed", "entitlement_reversed_before_grant"
		} else if job.State != "failed" && !expired && remoteErr == nil && !remote.Applied && (reversal || job.Operation == "restore" || (eligibility.Active && !remote.Reversed)) {
			dispatched = true
			// Even a failed response can follow a destination commit. Only the
			// independent lookup can confirm the operation.
			dispatchCtx, cancel := context.WithTimeout(ctx, job.RecoveryDeadlineAt.Sub(now))
			_ = adapter.Apply(dispatchCtx, job.EffectKey, job.PurchaseID, job.Operation)
			cancel()
			remote, remoteErr = adapter.Observe(ctx, job.EffectKey, job.PurchaseID, job.Operation)
			if matches() {
				state = "completed"
			}
		}
		if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
			return err
		}
		expired = !now.Before(job.RecoveryDeadlineAt)
		status := "unresolved"
		switch {
		case state == "completed" && (!expired || job.DestinationVerifiedAt != nil):
			status, reason = "matched", "destination_observation_matches"
		case state == "suppressed":
			status = "matched"
		case expired:
			state, status, reason = "failed", "needs_review", "recovery_deadline_exceeded"
		case remoteErr != nil:
			reason = "destination_unavailable"
		case remote.Applied || remote.Reversed:
			status, reason = "needs_review", "destination_effect_inconsistent"
		}
		if err := insertFulfillmentObservation(tx, job.EffectKey, status, reason, remote, remoteErr); err != nil {
			return err
		}
		if err := tx.Exec(`
            UPDATE external_fulfillment_jobs SET state=?,attempts=attempts+CASE WHEN ? THEN 1 ELSE 0 END,
			  recovery_reason=?,destination_verified_at=CASE WHEN ?='completed'
                THEN COALESCE(destination_verified_at,CAST(? AS timestamptz),CAST(? AS timestamptz)) ELSE destination_verified_at END,
              next_attempt_at=CASE WHEN ?='completed' THEN clock_timestamp()+interval '30 seconds'
				WHEN ?='failed' THEN clock_timestamp()+interval '5 seconds'
				ELSE LEAST(recovery_deadline_at,clock_timestamp()+make_interval(secs=>power(2,LEAST(attempts,4))::integer)) END
            WHERE effect_key=?
		`, state, dispatched, reason, state, job.DestinationVerifiedAt, now, state, state, job.EffectKey).Error; err != nil {
			return err
		}
		processed = true
		if boundary != nil {
			return boundary("before_external_fulfillment_commit")
		}
		return nil
	})
	if processed && err == nil && boundary != nil {
		err = boundary("after_external_fulfillment_commit")
	}
	return processed && err == nil, err
}

type FulfillmentObservation struct{ Applied, Granted, Active, Reversed bool }
type FulfillmentObserver interface {
	Observe(context.Context, string, string, string) (FulfillmentObservation, error)
}
type ExternalFulfillmentEvidence struct {
	ID, Status, Reason string
	Destination        *FulfillmentObservation
}

func insertFulfillmentObservation(tx *gorm.DB, key, status, reason string, remote FulfillmentObservation, remoteErr error) error {
	var applied, active, reversed *bool
	if remoteErr == nil {
		applied, active, reversed = &remote.Applied, &remote.Active, &remote.Reversed
	}
	return tx.Exec(`INSERT INTO external_fulfillment_observations
		(id,effect_key,status,reason,destination_applied,destination_active,destination_reversed) VALUES (?,?,?,?,?,?,?)`,
		uuid.NewString(), key, status, reason, applied, active, reversed).Error
}

func (d *DB) ReconcileExternalFulfillment(ctx context.Context, observer FulfillmentObserver, key string) (ExternalFulfillmentEvidence, error) {
	conn := d.WithContext(ctx)
	var binding struct{ PurchaseID, Operation string }
	read := conn.Raw("SELECT purchase_id,operation FROM external_fulfillment_jobs WHERE effect_key=?", key).Scan(&binding)
	if read.Error != nil {
		return ExternalFulfillmentEvidence{}, read.Error
	}
	if read.RowsAffected != 1 {
		return ExternalFulfillmentEvidence{}, fmt.Errorf("external fulfillment effect not found")
	}
	remote, remoteErr := observer.Observe(ctx, key, binding.PurchaseID, binding.Operation)
	evidence := ExternalFulfillmentEvidence{ID: uuid.NewString(), Status: "unresolved", Reason: "destination_unavailable"}
	err := conn.Transaction(func(tx *gorm.DB) error {
		var local struct {
			State  string
			Active bool
		}
		read := tx.Raw(`
            SELECT j.state,EXISTS(SELECT 1 FROM active_local_entitlements WHERE purchase_id=j.purchase_id) AS active
            FROM external_fulfillment_jobs j WHERE j.effect_key=? AND j.purchase_id=? AND j.operation=?
            FOR UPDATE OF j
        `, key, binding.PurchaseID, binding.Operation).Scan(&local)
		if read.Error != nil {
			return read.Error
		}
		if read.RowsAffected != 1 {
			return fmt.Errorf("external fulfillment binding changed")
		}
		var applied, active, reversed *bool
		if remoteErr == nil {
			applied, active, reversed = &remote.Applied, &remote.Active, &remote.Reversed
			evidence.Destination = &remote
			switch {
			case (local.State == "completed" && !remote.Applied) || remote.Active != local.Active:
				evidence.Status, evidence.Reason = "needs_review", "destination_effect_mismatch"
			case local.State == "completed" && binding.Operation == "reverse" && !remote.Reversed:
				evidence.Status, evidence.Reason = "needs_review", "destination_reversal_missing"
			case local.State == "completed" || local.State == "suppressed":
				evidence.Status, evidence.Reason = "matched", "destination_observation_matches"
			default:
				evidence.Reason = "coordinator_effect_unsettled"
			}
		}
		return tx.Exec(`
            INSERT INTO external_fulfillment_observations(id,effect_key,status,reason,destination_applied,destination_active,destination_reversed)
            VALUES (?,?,?,?,?,?,?)
        `, evidence.ID, key, evidence.Status, evidence.Reason, applied, active, reversed).Error
	})
	if err != nil {
		return ExternalFulfillmentEvidence{}, err
	}
	return evidence, nil
}
