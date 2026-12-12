package db

import (
	"context"
	"time"

	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
)

type refundFailureReader interface {
	AuthenticatedAccount(context.Context) (string, error)
	RetrieveRefundFailure(context.Context, string) (provider.RefundFailureEvidence, error)
}

func (d *DB) applyStripeRefundFailure(tx *gorm.DB, e *stripeInboxEvent, a stripeAttempt, prior string) (string, error) {
	reader, ok := d.refundClassifier.(refundFailureReader)
	if !ok {
		return "", nil
	}
	deferFailure := func() (string, error) {
		e.Reason = "refund_failure_evidence_unavailable"
		return "queued", nil
	}
	ctx, cancel := context.WithTimeout(tx.Statement.Context, 8*time.Second)
	defer cancel()
	account, err := reader.AuthenticatedAccount(ctx)
	if err != nil {
		return deferFailure()
	}
	if account != a.AccountID {
		return reviewStripeEvent(e, "refund_failure_account_mismatch")
	}
	observed, err := reader.RetrieveRefundFailure(ctx, e.ObjectID)
	if err != nil {
		return deferFailure()
	}
	if observed.RefundID != e.ObjectID || observed.PaymentID != e.PaymentID || observed.ChargeID != a.ChargeID || e.ChargeID != a.ChargeID ||
		observed.Currency != a.Currency || observed.AmountMinor != e.ObjectAmount {
		return reviewStripeEvent(e, "refund_failure_binding_mismatch")
	}
	if observed.Status != "failed" {
		return deferFailure()
	}
	var debitID, creditID string
	if observed.Debit != nil && observed.Credit != nil {
		debit, credit := observed.Debit, observed.Credit
		if debit.ID == "" || credit.ID == "" || debit.ID == credit.ID || debit.Source != e.ObjectID || credit.Source != e.ObjectID ||
			debit.Currency != a.Currency || credit.Currency != a.Currency || debit.Amount != -e.ObjectAmount || credit.Amount != e.ObjectAmount ||
			debit.Category != "refund" || (credit.Type != "refund_failure" && credit.Category != "refund_failure") {
			return reviewStripeEvent(e, "refund_failure_balance_mismatch")
		}
		debitID, creditID = debit.ID, credit.ID
	} else if prior == "succeeded" || observed.Debit != nil || observed.Credit != nil {
		return deferFailure()
	}
	var restoreExternal bool
	if prior == "succeeded" {
		// A completed external or provisional reversal has its own obligation.
		// Keep access denied until the destination can be reconciled explicitly.
		var external, provisional, posted bool
		if err := tx.Raw(`SELECT
			EXISTS (SELECT 1 FROM external_fulfillment_jobs WHERE purchase_id=? AND operation='reverse') AS external,
			EXISTS (SELECT 1 FROM compensation_jobs WHERE purchase_id=?) AS provisional,
			EXISTS (SELECT 1 FROM ledger_entries WHERE purchase_id=? AND source='stripe' AND entry_type='refund'
			AND source_ref=? AND currency=? AND amount_minor=?) AS posted`, a.PurchaseID, a.PurchaseID, a.PurchaseID,
			e.ObjectID, a.Currency, -e.ObjectAmount).Row().Scan(&external, &provisional, &posted); err != nil {
			return "", err
		}
		if provisional {
			return reviewStripeEvent(e, "refund_failure_external_reversal_requires_reconciliation")
		}
		if external {
			var recovery struct {
				Eligible, Reversed, AwaitingReversal bool
			}
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM external_fulfillment_jobs WHERE purchase_id=?
				AND operation='grant' AND state='completed' AND destination_verified_at IS NOT NULL)
				AND NOT EXISTS (SELECT 1 FROM external_fulfillment_jobs WHERE purchase_id=? AND operation IN ('restore','revoke_restored'))
				AND NOT EXISTS (SELECT 1 FROM stripe_disputes WHERE payment_attempt_id=? AND status NOT IN ('won','warning_closed','prevented')) AS eligible,
				state='completed' AND destination_verified_at IS NOT NULL AS reversed,
				state='queued' AND recovery_deadline_at>clock_timestamp() AS awaiting_reversal
				FROM external_fulfillment_jobs WHERE purchase_id=? AND operation='reverse'`,
				a.PurchaseID, a.PurchaseID, a.ID, a.PurchaseID).Scan(&recovery).Error; err != nil {
				return "", err
			}
			if recovery.Eligible && recovery.AwaitingReversal {
				return deferFailure()
			}
			if !recovery.Eligible || !recovery.Reversed {
				return reviewStripeEvent(e, "refund_failure_external_reversal_requires_reconciliation")
			}
			restoreExternal = true
		}
		if !posted || a.RefundedMinor < e.ObjectAmount || a.CaptureMinor <= 0 {
			return reviewStripeEvent(e, "refund_failure_original_posting_mismatch")
		}
	}
	if err := tx.Exec(`INSERT INTO stripe_refund_failure_reconciliations(refund_id,provider_event_id,purchase_id,amount_minor,debit_id,credit_id)
		VALUES (?,?,?,?,NULLIF(?,''),NULLIF(?,''))`, e.ObjectID, e.ID, a.PurchaseID, e.ObjectAmount, debitID, creditID).Error; err != nil {
		return "", err
	}
	if err := tx.Exec("UPDATE stripe_refunds SET state='failed' WHERE provider_refund_id=?", e.ObjectID).Error; err != nil {
		return "", err
	}
	if prior == "pending" {
		return "processed", nil
	}
	if err := appendStripeLedger(tx, a, "refund_failure", e.ObjectID, e.ObjectAmount); err != nil {
		return "", err
	}
	total := a.RefundedMinor - e.ObjectAmount
	var lostDispute bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM stripe_disputes WHERE payment_attempt_id=? AND status='lost')`, a.ID).Scan(&lostDispute).Error; err != nil {
		return "", err
	}
	if !lostDispute {
		if err := rewriteRefundedUnits(tx, a.PurchaseID, total, true); err != nil {
			return "", err
		}
	}
	if err := tx.Exec("UPDATE payment_attempts SET refunded_minor=? WHERE id=?", total, a.ID).Error; err != nil {
		return "", err
	}
	next := "partially_refunded"
	if total == 0 {
		next = "succeeded"
	}
	if err := tx.Exec("SELECT set_config('intentguard.stripe_refund_failure_event',?,true)", e.ID).Error; err != nil {
		return "", err
	}
	if err := tx.Exec("UPDATE purchases SET state=? WHERE id=?", next, a.PurchaseID).Error; err != nil {
		return "", err
	}
	if restoreExternal && !lostDispute {
		if err := enqueueExternalFulfillment(tx, a.PurchaseID, "restore"); err != nil {
			return "", err
		}
	}
	return "processed", nil
}
