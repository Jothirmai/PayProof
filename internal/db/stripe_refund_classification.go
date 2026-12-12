package db

import (
	"context"
	"time"

	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
)

type RefundBalanceReader interface {
	AuthenticatedAccount(context.Context) (string, error)
	RetrieveRefundBalance(context.Context, string) (provider.RefundBalanceEvidence, error)
}

// SetStripeRefundClassifier configures the inbox worker before it starts.
func (d *DB) SetStripeRefundClassifier(reader RefundBalanceReader) { d.refundClassifier = reader }

func (d *DB) classifyPartialCaptureRefund(tx *gorm.DB, e *stripeInboxEvent, a stripeAttempt, state string) (string, error) {
	if a.CaptureMinor <= 0 || a.ChargeID == "" || e.ChargeID != a.ChargeID || a.AccountID == "" {
		return reviewStripeEvent(e, "partial_capture_refund_binding_mismatch")
	}
	var saved struct {
		PaymentAttemptID, Category string
		AmountMinor                int64
	}
	row := tx.Raw(`SELECT payment_attempt_id,category,amount_minor FROM stripe_refund_balance_evidence WHERE refund_id=?`, e.ObjectID).Scan(&saved)
	if row.Error != nil {
		return "", row.Error
	}
	if row.RowsAffected == 1 {
		if saved.PaymentAttemptID != a.ID || saved.AmountMinor != e.ObjectAmount {
			return reviewStripeEvent(e, "refund_classification_conflict")
		}
		if saved.Category == "partial_capture_reversal" {
			if state != "pending" && state != "succeeded" {
				return reviewStripeEvent(e, "refund_terminal_conflict")
			}
			return "processed", nil
		}
		return "", nil
	}
	if state != "succeeded" {
		return "", nil
	}
	deferClassification := func() (string, error) {
		e.Reason = "refund_classification_unavailable"
		return "queued", nil
	}
	if d.refundClassifier == nil {
		return deferClassification()
	}
	ctx, cancel := context.WithTimeout(tx.Statement.Context, 8*time.Second)
	defer cancel()
	account, err := d.refundClassifier.AuthenticatedAccount(ctx)
	if err != nil || account != a.AccountID {
		return deferClassification()
	}
	verified, err := d.refundClassifier.RetrieveRefundBalance(ctx, e.ObjectID)
	if err != nil {
		return deferClassification()
	}
	if verified.RefundID != e.ObjectID || verified.PaymentID != e.PaymentID || verified.ChargeID != a.ChargeID ||
		verified.Currency != e.Currency || verified.AmountMinor != e.ObjectAmount || verified.BalanceID == "" ||
		(verified.Category != "refund" && verified.Category != "partial_capture_reversal") {
		return reviewStripeEvent(e, "refund_classification_conflict")
	}
	if verified.Category == "partial_capture_reversal" {
		var previous int64
		if err := tx.Raw(`SELECT COALESCE(sum(amount_minor),0) FROM stripe_refund_balance_evidence
			WHERE payment_attempt_id=? AND category='partial_capture_reversal'`, a.ID).Scan(&previous).Error; err != nil {
			return "", err
		}
		if e.ObjectAmount > a.AmountMinor-a.CaptureMinor-previous {
			return reviewStripeEvent(e, "reversal_exceeds_uncaptured_amount")
		}
		var historical bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM stripe_refunds WHERE provider_refund_id=? AND state IN ('succeeded','failed','canceled'))`, e.ObjectID).Scan(&historical).Error; err != nil {
			return "", err
		}
		if historical {
			return reviewStripeEvent(e, "historical_reversal_requires_reconciliation")
		}
	}
	insert := tx.Exec(`INSERT INTO stripe_refund_balance_evidence(refund_id,payment_attempt_id,provider_event_id,balance_transaction_id,category,amount_minor)
		VALUES (?,?,?,?,?,?) ON CONFLICT DO NOTHING`, e.ObjectID, a.ID, e.ID, verified.BalanceID, verified.Category, e.ObjectAmount)
	if insert.Error != nil {
		return "", insert.Error
	}
	if insert.RowsAffected != 1 {
		return reviewStripeEvent(e, "refund_classification_conflict")
	}
	if verified.Category == "partial_capture_reversal" {
		return "processed", nil
	}
	return "", nil
}
