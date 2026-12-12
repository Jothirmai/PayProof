package db

import (
	"time"

	"gorm.io/gorm"
)

func disputeStatus(status string) (known, terminal bool) {
	switch status {
	case "warning_needs_response", "warning_under_review", "needs_response", "under_review", "appeal_needs_response", "appeal_under_review":
		return true, false
	case "won", "lost", "warning_closed", "prevented":
		return true, true
	default:
		return false, false
	}
}

func (d *DB) SetStripeDisputeReader(reader disputeEvidenceProvider) { d.disputeReader = reader }

func (d *DB) applyStripeDispute(tx *gorm.DB, e *stripeInboxEvent) (string, error) {
	known, terminal := disputeStatus(e.PaymentStatus)
	if !known || e.ObjectID == "" || e.PaymentID == "" || e.ChargeID == "" || e.ObjectAmount <= 0 || e.OccurredAt.IsZero() {
		return reviewStripeEvent(e, "invalid_dispute_evidence")
	}
	if e.Type == "charge.dispute.closed" && e.PaymentStatus != "lost" && e.PaymentStatus != "won" && e.PaymentStatus != "warning_closed" {
		return reviewStripeEvent(e, "unexpected_dispute_close_status")
	}
	a, found, err := lockStripeAttempt(tx, e.PaymentID)
	if err != nil {
		return "", err
	}
	if !found || !a.RequiresQuote || !a.QuoteMatches || a.AccountID == "" || a.AccountID != e.AccountID ||
		a.Currency != e.Currency || e.ObjectAmount > a.AmountMinor {
		return reviewStripeEvent(e, "dispute_binding_mismatch")
	}
	if a.AttemptState != "succeeded" {
		if a.AttemptState == "canceled" {
			return reviewStripeEvent(e, "dispute_on_canceled_payment")
		}
		return "awaiting_capture", nil
	}
	if a.ChargeID != e.ChargeID || e.ObjectAmount > a.CaptureMinor {
		return reviewStripeEvent(e, "dispute_capture_mismatch")
	}
	var prior struct {
		PaymentAttemptID, ChargeID, Currency, Status string
		AmountMinor                                  int64
		OccurredAt                                   time.Time
	}
	read := tx.Raw("SELECT * FROM stripe_disputes WHERE dispute_id=? FOR UPDATE", e.ObjectID).Scan(&prior)
	if read.Error != nil {
		return "", read.Error
	}
	hasPrior := read.RowsAffected == 1
	if hasPrior && (prior.PaymentAttemptID != a.ID || prior.ChargeID != e.ChargeID || prior.Currency != e.Currency || prior.AmountMinor != e.ObjectAmount) {
		return reviewStripeEvent(e, "dispute_identity_conflict")
	}
	_, priorTerminal := disputeStatus(prior.Status)
	appeal := e.PaymentStatus == "appeal_needs_response" || e.PaymentStatus == "appeal_under_review"
	if terminal || (priorTerminal && (appeal || e.OccurredAt.After(prior.OccurredAt))) {
		observed, outcome, err := d.observeDisputeState(tx, e, a)
		if outcome == "needs_review" && err == nil {
			e.Reason = "dispute_terminal_unresolved"
			return "queued", nil
		}
		if outcome != "" || err != nil {
			return outcome, err
		}
		if err := tx.Exec(`INSERT INTO dispute_terminal_observations(provider_event_id,dispute_id,provider_status,stripe_account_id)
			VALUES (?,?,?,?) ON CONFLICT DO NOTHING`, e.ID, e.ObjectID, observed, a.AccountID).Error; err != nil {
			return "", err
		}
		if priorTerminal && observed == prior.Status {
			// A distinct Event can carry an obsolete terminal snapshot. Its
			// current provider state corroborates the already committed result.
			return "processed", nil
		}
		if priorTerminal || observed != e.PaymentStatus {
			e.Reason = "dispute_terminal_unresolved"
			return "queued", nil
		}
	}
	if hasPrior {
		if prior.Status == e.PaymentStatus {
			return "processed", nil
		}
		if priorTerminal {
			return "processed", nil
		}
		if !terminal && e.OccurredAt.Equal(prior.OccurredAt) {
			return d.reconcileDisputeOrder(tx, e, a)
		}
		if !terminal && e.OccurredAt.Before(prior.OccurredAt) {
			return "processed", nil
		}
		if err := tx.Exec("UPDATE stripe_disputes SET status=?,occurred_at=GREATEST(occurred_at,?) WHERE dispute_id=?", e.PaymentStatus, e.OccurredAt, e.ObjectID).Error; err != nil {
			return "", err
		}
	} else {
		inserted := tx.Exec(`INSERT INTO stripe_disputes(dispute_id,payment_attempt_id,charge_id,amount_minor,currency,status,occurred_at)
			VALUES (?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, e.ObjectID, a.ID, e.ChargeID, e.ObjectAmount, e.Currency, e.PaymentStatus, e.OccurredAt)
		if inserted.Error != nil {
			return "", inserted.Error
		}
		if inserted.RowsAffected != 1 {
			return reviewStripeEvent(e, "dispute_identity_conflict")
		}
	}
	if e.PaymentStatus == "lost" {
		if err := tx.Exec("UPDATE local_entitlements SET reversed_at=clock_timestamp(),reversed_quantity=quantity WHERE purchase_id=? AND reversed_at IS NULL", a.PurchaseID).Error; err != nil {
			return "", err
		}
		if err := tx.Exec("UPDATE local_entitlement_items SET reversed_quantity=quantity WHERE purchase_id=?", a.PurchaseID).Error; err != nil {
			return "", err
		}
		if err := enqueueExternalFulfillment(tx, a.PurchaseID, "reverse"); err != nil {
			return "", err
		}

		if err := enqueueCompensation(tx, a.PurchaseID); err != nil {
			return "", err
		}
	}
	return "processed", nil
}

func (d *DB) reconcileDisputeOrder(tx *gorm.DB, e *stripeInboxEvent, a stripeAttempt) (string, error) {
	observed, outcome, err := d.observeDisputeState(tx, e, a)
	if outcome != "" || err != nil {
		return outcome, err
	}
	if _, terminal := disputeStatus(observed); terminal {
		// Keep the open snapshot in the queue until its signed terminal
		// counterpart can commit. A GET alone must not cause a terminal effect.
		e.Reason = "dispute_terminal_unresolved"
		return "queued", nil
	}
	if err := tx.Exec(`INSERT INTO dispute_order_observations(provider_event_id,dispute_id,provider_status,stripe_account_id)
		VALUES (?,?,?,?)`, e.ID, e.ObjectID, observed, a.AccountID).Error; err != nil {
		return "", err
	}
	return "processed", tx.Exec("UPDATE stripe_disputes SET status=? WHERE dispute_id=?", observed, e.ObjectID).Error
}

func (d *DB) observeDisputeState(tx *gorm.DB, e *stripeInboxEvent, a stripeAttempt) (string, string, error) {
	deferRead := func() (string, string, error) {
		e.Reason = "dispute_order_read_unavailable"
		return "", "queued", nil
	}
	if d.disputeReader == nil {
		return deferRead()
	}
	ctx := tx.Statement.Context
	account, err := d.disputeReader.AuthenticatedAccount(ctx)
	if err != nil {
		return deferRead()
	}
	if account != a.AccountID {
		e.Reason = "dispute_order_account_mismatch"
		return "", "needs_review", nil
	}
	observed, err := d.disputeReader.RetrieveDispute(ctx, e.ObjectID)
	if err != nil {
		return deferRead()
	}
	known, _ := disputeStatus(observed.Status)
	if !known || observed.ID != e.ObjectID || observed.PaymentID != e.PaymentID || observed.ChargeID != a.ChargeID ||
		observed.AmountMinor != e.ObjectAmount || observed.Currency != a.Currency {
		e.Reason = "dispute_order_provider_binding_mismatch"
		return "", "needs_review", nil
	}
	return observed.Status, "", nil
}
