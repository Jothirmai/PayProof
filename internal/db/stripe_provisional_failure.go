package db

import (
	"context"

	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
)

type StripeFailureReader interface {
	AuthenticatedAccount(context.Context) (string, error)
	RetrievePayment(context.Context, string) (provider.PaymentSnapshot, error)
}

func (d *DB) SetStripeFailureReader(reader StripeFailureReader) { d.failureReader = reader }

// authenticateProvisionalFailure prevents a delayed retryable decline from
// undoing a grant made after a later successful authorization.
func (d *DB) authenticateProvisionalFailure(tx *gorm.DB, event *stripeInboxEvent, attempt stripeAttempt) (string, error) {
	var mode string
	grant := tx.Raw(`SELECT safe_mode FROM provisional_grant_authorizations WHERE purchase_id=?`, attempt.PurchaseID).Scan(&mode)
	if grant.Error != nil {
		return "", grant.Error
	}
	if grant.RowsAffected == 0 {
		// A signed processing snapshot can precede the grant. A stale
		// failure must not release the held inventory in that interval.
		var processing bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM provider_events WHERE provider='stripe' AND origin='stripe_sandbox'
			AND verified_signature AND stripe_account_id=? AND provider_payment_id=? AND currency=? AND object_amount_minor=?
			AND event_type='payment_intent.processing' AND payment_status='processing')`, attempt.AccountID, event.PaymentID,
			attempt.Currency, attempt.AmountMinor).Scan(&processing).Error; err != nil || !processing {
			return "", err
		}
		var debit bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM managed_sandbox_debit_modes WHERE purchase_id=?)`, attempt.PurchaseID).Scan(&debit).Error; err != nil || !debit {
			return "", err
		}
		mode = "operator_sandbox_debit_processing"
	}
	if d.failureReader == nil {
		event.Reason = "provisional_failure_read_unavailable"
		return "queued", nil
	}
	ctx := tx.Statement.Context
	account, err := d.failureReader.AuthenticatedAccount(ctx)
	if err != nil {
		event.Reason = "provisional_failure_read_unavailable"
		return "queued", nil
	}
	if account != attempt.AccountID {
		return reviewStripeEvent(event, "provisional_failure_account_mismatch")
	}
	payment, err := d.failureReader.RetrievePayment(ctx, event.PaymentID)
	if err != nil {
		event.Reason = "provisional_failure_read_unavailable"
		return "queued", nil
	}
	captureMethod := "manual"
	if mode == "operator_sandbox_debit_processing" {
		captureMethod = "automatic"
	}
	if payment.ProviderID != event.PaymentID || payment.AmountMinor != attempt.AmountMinor || payment.Currency != attempt.Currency || payment.CaptureMethod != captureMethod {
		return reviewStripeEvent(event, "provisional_failure_payment_mismatch")
	}
	switch payment.Status {
	case "requires_payment_method":
		if payment.CapturedMinor != 0 {
			return reviewStripeEvent(event, "provisional_failure_payment_mismatch")
		}
	case "requires_capture", "requires_confirmation", "requires_action", "processing", "succeeded", "canceled":
	default:
		return reviewStripeEvent(event, "provisional_failure_unknown_provider_status")
	}
	if err := tx.Exec(`INSERT INTO provisional_failure_observations(provider_event_id,purchase_id,payment_id,stripe_account_id,provider_status)
		VALUES (?,?,?,?,?)`, event.ID, attempt.PurchaseID, event.PaymentID, account, payment.Status).Error; err != nil {
		return "", err
	}
	if payment.Status != "requires_payment_method" {
		event.Reason = "provisional_failure_obsolete"
		return "ignored", nil
	}
	return "", nil
}
