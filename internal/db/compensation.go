package db

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
)

var ErrCompensationConflict = errors.New("destination compensation binding conflict")
var ErrCompensationTargetMissing = errors.New("destination has no entitlement to reverse")

// CompensationAdapter must reconcile a repeated key to the same reversal.
// Applied reads the destination's durable inbox and effect, independently of Reverse.
type CompensationAdapter interface {
	Reverse(context.Context, string, string) error
	Applied(context.Context, string, string) (bool, error)
}

// ReferenceCompensation uses a separate transaction at the effect boundary.
// Repeating a key after an ambiguous commit is safe.
type ReferenceCompensation struct{ Database *DB }

func (a ReferenceCompensation) Reverse(ctx context.Context, key, purchase string) error {
	return a.Database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var target string
		locked := tx.Raw("SELECT purchase_id::text FROM reference_external_entitlements WHERE purchase_id=? FOR UPDATE", purchase).Scan(&target)
		if locked.Error != nil {
			return locked.Error
		}
		if locked.RowsAffected != 1 {
			return ErrCompensationTargetMissing
		}
		write := tx.Exec(`
            INSERT INTO reference_compensation_inbox(effect_key,purchase_id) VALUES (?,?)
            ON CONFLICT DO NOTHING
        `, key, purchase)
		if write.Error != nil {
			return write.Error
		}
		if write.RowsAffected == 0 {
			var bound string
			if err := tx.Raw("SELECT purchase_id FROM reference_compensation_inbox WHERE effect_key=?", key).Scan(&bound).Error; err != nil {
				return err
			}
			if bound != purchase {
				return ErrCompensationConflict
			}
		}
		return tx.Exec(`
            UPDATE reference_external_entitlements SET reversed_at=clock_timestamp()
            WHERE purchase_id=? AND reversed_at IS NULL
        `, purchase).Error
	})
}

func (a ReferenceCompensation) Applied(ctx context.Context, key, purchase string) (bool, error) {
	var observed struct {
		PurchaseID string
		Applied    bool
	}
	read := a.Database.WithContext(ctx).Raw(`
        SELECT i.purchase_id,(e.reversed_at IS NOT NULL) AS applied
        FROM reference_compensation_inbox i LEFT JOIN reference_external_entitlements e USING(purchase_id)
        WHERE i.effect_key=?
    `, key).Scan(&observed)
	if read.Error != nil {
		return false, read.Error
	}
	if read.RowsAffected == 0 {
		return false, nil
	}
	if observed.PurchaseID != purchase {
		return false, ErrCompensationConflict
	}
	return observed.Applied, nil
}

// ProvisionalAccess evaluates the reversible entitlement against current local
// authorization. A committed failure denies access before transport reverses it.
func (a ReferenceCompensation) ProvisionalAccess(ctx context.Context, purchase string) (bool, error) {
	if id, err := uuid.Parse(purchase); err != nil || id.String() != purchase {
		return false, ErrQuoteMismatch
	}
	var active bool
	err := a.Database.WithContext(ctx).Raw(`SELECT EXISTS (
		SELECT 1 FROM reference_external_entitlements e
		JOIN provisional_grant_authorizations g USING(purchase_id)
		JOIN approved_quotes q USING(purchase_id)
		JOIN inventory_reservations r USING(purchase_id)
		JOIN approved_payment_expiry w USING(purchase_id)
		JOIN purchases p ON p.id=e.purchase_id
		JOIN intents i ON i.id=p.intent_id AND i.id=g.approval_id
		LEFT JOIN reusable_grant_allocations a USING(purchase_id)
		LEFT JOIN reusable_payment_grants rg ON rg.id=a.grant_id
		WHERE e.purchase_id=? AND e.reversed_at IS NULL AND r.status='held' AND i.status='APPROVED'
		AND p.state IN ('pending','processing')
		AND clock_timestamp()>=w.issued_at
		AND clock_timestamp()<LEAST(w.deadline_at,q.expires_at,i.expires_at,rg.expires_at)
		AND NOT EXISTS (SELECT 1 FROM managed_revocation_evidence v WHERE v.intent_id=i.id)
		AND NOT EXISTS (SELECT 1 FROM approvals x WHERE x.intent_id=i.id AND (x.status='REVOKED' OR x.revoked_at IS NOT NULL))
		AND NOT EXISTS (SELECT 1 FROM compensation_jobs j WHERE j.purchase_id=e.purchase_id)
		AND NOT EXISTS (SELECT 1 FROM inbox n JOIN provider_events v ON v.id=n.provider_event_id
			WHERE n.processing_state IN ('queued','needs_review') AND v.provider='stripe' AND v.origin='stripe_sandbox'
			AND v.verified_signature AND v.provider_payment_id=g.payment_id AND v.stripe_account_id=g.stripe_account_id
			AND v.currency=g.currency AND v.object_amount_minor=g.authorized_minor
			AND ((v.event_type='payment_intent.payment_failed' AND v.payment_status='requires_payment_method')
				OR (v.event_type='payment_intent.canceled' AND v.payment_status='canceled')))
	)`, purchase).Scan(&active).Error
	return active, err
}

func enqueueCompensation(tx *gorm.DB, purchase string) error {
	return tx.Exec(`
        INSERT INTO compensation_jobs(effect_key,purchase_id)
        SELECT 'reverse-entitlement:' || p.id::text,p.id FROM purchases p WHERE p.id=? AND (
            EXISTS (SELECT 1 FROM provisional_grant_authorizations g WHERE g.purchase_id=p.id) OR
            EXISTS (SELECT 1 FROM reference_external_entitlements e WHERE e.purchase_id=p.id))
        ON CONFLICT DO NOTHING
    `, purchase).Error
}

func (d *DB) ProcessCompensation(ctx context.Context, adapter CompensationAdapter) (bool, error) {
	return d.processCompensation(ctx, adapter, nil)
}

func (d *DB) processCompensation(ctx context.Context, adapter CompensationAdapter, boundary func(string) error) (bool, error) {
	processed := false
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var next struct {
			EffectKey, PurchaseID string
			Attempts              int
		}
		selected := tx.Raw(`
            SELECT effect_key,purchase_id,attempts FROM compensation_jobs
            WHERE state='queued' AND next_attempt_at<=clock_timestamp()
            ORDER BY next_attempt_at,effect_key LIMIT 1 FOR UPDATE SKIP LOCKED
        `).Scan(&next)
		if selected.Error != nil || selected.RowsAffected == 0 {
			return selected.Error
		}
		requestDisposition := "not_sent"
		observe := func() string {
			applied, err := adapter.Applied(ctx, next.EffectKey, next.PurchaseID)
			switch {
			case errors.Is(err, ErrCompensationConflict):
				return "conflict"
			case err != nil:
				return "unavailable"
			case applied:
				return "applied"
			default:
				return "not_applied"
			}
		}
		destination := observe()
		if destination == "not_applied" {
			if err := adapter.Reverse(ctx, next.EffectKey, next.PurchaseID); err != nil {
				requestDisposition = "uncertain"
			} else {
				requestDisposition = "accepted"
			}
			destination = observe()
		}
		state := "queued"
		if destination == "applied" {
			state = "completed"
		}
		if destination == "conflict" {
			state = "failed"
		}
		if err := tx.Exec(`INSERT INTO compensation_observations
			(effect_key,attempt,request_disposition,destination_disposition) VALUES (?,?,?,?)`,
			next.EffectKey, next.Attempts+1, requestDisposition, destination).Error; err != nil {
			return err
		}
		if boundary != nil {
			if err := boundary("before_compensation_commit"); err != nil {
				return err
			}
		}
		if err := tx.Exec(`
            UPDATE compensation_jobs SET state=?,attempts=attempts+1,
              next_attempt_at=clock_timestamp()+make_interval(secs=>power(2,LEAST(attempts,8))::integer)
            WHERE effect_key=?
        `, state, next.EffectKey).Error; err != nil {
			return err
		}
		processed = true
		return nil
	})
	if processed && err == nil && boundary != nil {
		err = boundary("after_compensation_commit")
	}
	return processed && err == nil, err
}

// GrantReferenceProvisional is deliberately opt-in and restricted to an
// authenticated table owner. It records a reference external effect only
// while an approved payment has held inventory and awaits a provider result.
func (d *DB) GrantReferenceProvisional(ctx context.Context, api provisionalPaymentObserver, purchase string) error {
	return d.grantReferenceProvisional(ctx, api, purchase, nil)
}

type provisionalPaymentObserver interface {
	AuthenticatedAccount(context.Context) (string, error)
	RetrievePayment(context.Context, string) (provider.PaymentSnapshot, error)
}

func (d *DB) grantReferenceProvisional(ctx context.Context, api provisionalPaymentObserver, purchase string, committed func()) error {
	if _, err := uuid.Parse(purchase); err != nil {
		return ErrQuoteMismatch
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil {
		return err
	}
	granted := false
	err = d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var binding struct {
			ApprovalID, PaymentID, Currency, DispatchAttemptID string
			AmountMinor                                        int64
			SandboxBankDebit                                   bool
		}
		match := tx.Raw(`
            SELECT i.id AS approval_id,d.payment_id,q.currency,q.amount_minor,j.attempt_id AS dispatch_attempt_id,
              EXISTS(SELECT 1 FROM managed_sandbox_debit_modes b WHERE b.purchase_id=p.id) AS sandbox_bank_debit
            FROM purchases p JOIN intents i ON i.id=p.intent_id
            JOIN approved_quotes q ON q.purchase_id=p.id JOIN inventory_reservations r ON r.purchase_id=p.id
            JOIN quote_approval_claims c ON c.intent_id=i.id AND c.purchase_id=p.id
            JOIN approved_payment_dispatches d ON d.purchase_id=p.id AND d.operation='confirm'
                AND d.quote_fingerprint=q.request_fingerprint AND d.amount_minor=q.amount_minor
            JOIN payment_attempts a ON a.purchase_id=p.id AND a.provider='stripe'
                AND a.idempotency_key=q.request_key AND a.provider_payment_id=d.payment_id
                AND a.currency=q.currency AND a.amount_minor=q.amount_minor
            JOIN payment_requests pr ON pr.request_key=q.request_key AND pr.provider_payment_id=d.payment_id
            JOIN payment_dispatch_expiry_journal j ON j.purchase_id=d.purchase_id AND j.operation=d.operation
                AND j.request_key=d.request_key AND j.payment_id=d.payment_id
                AND j.phase='provider_confirmed' AND j.stripe_account_id=q.stripe_account_id
            WHERE p.id=? AND p.state IN ('pending','processing') AND i.status='APPROVED' AND r.status='held'
                AND a.state IN ('pending','processing') AND q.stripe_account_id=? AND i.stripe_account_id=q.stripe_account_id
                AND i.merchant_id=q.merchant_id AND i.currency=q.currency AND i.max_total_minor>=q.amount_minor
                AND LEAST(i.expires_at,q.expires_at)>clock_timestamp()
                AND approved_cart_is_valid(p.id)
                AND NOT EXISTS (SELECT 1 FROM approved_payment_dispatches cap WHERE cap.purchase_id=p.id AND cap.operation='capture')
                AND EXISTS (SELECT 1 FROM pg_class WHERE oid='reference_external_entitlements'::regclass
                  AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user))
            ORDER BY j.recorded_at DESC,j.attempt_id LIMIT 1 FOR UPDATE OF p,i,r,a
        `, purchase, account).Scan(&binding)
		if match.Error != nil {
			return match.Error
		}
		if match.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		var approvals []struct{ Revoked bool }
		if err := tx.Raw(`SELECT (status='REVOKED' OR revoked_at IS NOT NULL) AS revoked FROM approvals
			WHERE intent_id=? ORDER BY id FOR UPDATE`, binding.ApprovalID).Scan(&approvals).Error; err != nil {
			return err
		}
		for _, a := range approvals {
			if a.Revoked {
				return ErrQuoteMismatch
			}
		}
		var revoked bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM managed_revocation_evidence WHERE intent_id=?)", binding.ApprovalID).Scan(&revoked).Error; err != nil {
			return err
		}
		if revoked {
			return ErrQuoteMismatch
		}
		var replay bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM provisional_grant_authorizations g
			JOIN reference_external_entitlements e USING(purchase_id) WHERE g.purchase_id=?
			AND g.approval_id=? AND g.stripe_account_id=? AND g.payment_id=? AND e.reversed_at IS NULL)`,
			purchase, binding.ApprovalID, account, binding.PaymentID).Scan(&replay).Error; err != nil {
			return err
		}
		if replay {
			return nil
		}
		var lockedGrant string
		if err := tx.Raw(`SELECT g.id FROM reusable_grant_allocations a JOIN reusable_payment_grants g
			ON g.id=a.grant_id WHERE a.purchase_id=? FOR SHARE OF g`, purchase).Scan(&lockedGrant).Error; err != nil {
			return err
		}
		state, captureMethod, mode := "requires_capture", "manual", "operator_reference_pre_capture"
		if binding.SandboxBankDebit {
			state, captureMethod, mode = "processing", "automatic", "operator_sandbox_debit_processing"
			var signed bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM provider_events WHERE provider='stripe' AND origin='stripe_sandbox'
				AND verified_signature AND stripe_account_id=? AND provider_payment_id=? AND currency=? AND object_amount_minor=?
				AND event_type='payment_intent.processing' AND payment_status='processing')`, account, binding.PaymentID, binding.Currency, binding.AmountMinor).Scan(&signed).Error; err != nil {
				return err
			}
			if !signed {
				return ErrPaymentOutcomeUnknown
			}
			var unresolved bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM inbox n JOIN provider_events v ON v.id=n.provider_event_id
				WHERE n.processing_state IN ('queued','needs_review') AND v.provider='stripe' AND v.origin='stripe_sandbox'
				AND v.verified_signature AND v.provider_payment_id=? AND v.stripe_account_id=? AND v.currency=? AND v.object_amount_minor=?
				AND ((v.event_type='payment_intent.payment_failed' AND v.payment_status='requires_payment_method')
					OR (v.event_type='payment_intent.canceled' AND v.payment_status='canceled')))`, binding.PaymentID, account,
				binding.Currency, binding.AmountMinor).Scan(&unresolved).Error; err != nil {
				return err
			}
			if unresolved {
				return ErrPaymentOutcomeUnknown
			}
		}
		snapshot, err := api.RetrievePayment(ctx, binding.PaymentID)
		if err != nil || snapshot.ProviderID != binding.PaymentID || snapshot.Status != state ||
			snapshot.CaptureMethod != captureMethod || snapshot.CapturedMinor != 0 || snapshot.Currency != binding.Currency ||
			snapshot.AmountMinor != binding.AmountMinor {
			return ErrPaymentOutcomeUnknown
		}
		window, _, err := readDispatchWindowAt(tx, purchase, nil)
		if err != nil {
			return err
		}
		record := tx.Exec(`INSERT INTO provisional_grant_authorizations
			(purchase_id,approval_id,dispatch_attempt_id,stripe_account_id,payment_id,provider_state,currency,authorized_minor,safe_mode,effect,destination,effect_key)
			SELECT ?,?,?,?,?,?,?,?,?,?,?,? WHERE clock_timestamp() < CAST(? AS timestamptz)`,
			purchase, binding.ApprovalID, binding.DispatchAttemptID, account, snapshot.ProviderID, snapshot.Status, snapshot.Currency, snapshot.AmountMinor,
			mode, "grant_provisional_entitlement", "postgres_reference_entitlements", "grant-provisional-entitlement:"+purchase,
			window.DeadlineAt)
		if record.Error != nil {
			return record.Error
		}
		if record.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		if err := tx.Exec("INSERT INTO reference_external_entitlements(purchase_id) VALUES (?)", purchase).Error; err != nil {
			return err
		}
		granted = true
		return nil
	})
	if err == nil && granted && committed != nil {
		committed()
	}
	return err
}
