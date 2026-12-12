package db

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// RecoverStripeCapture settles a direct-account capture from authenticated API
// evidence. The quarantined signed webhook remains unchanged.
func (d *DB) RecoverStripeCapture(ctx context.Context, api captureEvidenceProvider, purchase, eventID, paymentID string) (bool, error) {
	if _, err := uuid.Parse(purchase); err != nil || eventID == "" || paymentID == "" {
		return false, ErrQuoteMismatch
	}
	var expected string
	read := d.WithContext(ctx).Raw(`SELECT q.stripe_account_id FROM approved_quotes q
		JOIN payment_attempts a ON a.purchase_id=q.purchase_id AND a.idempotency_key=q.request_key
		WHERE q.purchase_id=? AND a.provider='stripe' AND a.provider_payment_id=? AND EXISTS (
		 SELECT 1 FROM pg_class WHERE oid='stripe_capture_recoveries'::regclass
		 AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user))`, purchase, paymentID).Scan(&expected)
	if read.Error != nil {
		return false, read.Error
	}
	if read.RowsAffected != 1 || expected == "" {
		return false, ErrQuoteMismatch
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil || account != expected {
		return false, fmt.Errorf("could not verify the expected Stripe account")
	}
	charge, err := api.RetrieveCapturedCharge(ctx, paymentID)
	if err != nil || charge.PaymentStatus != "succeeded" || charge.CapturedMinor <= 0 || charge.RefundedMinor != 0 || charge.ID == "" {
		return false, fmt.Errorf("could not verify an unrefunded successful Stripe capture")
	}
	applied := false
	err = d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Match the worker's lock order: inbox first, then payment/purchase.
		var evidence stripeInboxEvent
		row := tx.Raw(`SELECT e.id,e.stripe_charge_id AS charge_id,e.amount_received_minor AS amount,e.currency
			FROM provider_events e JOIN inbox i ON i.provider_event_id=e.id
			WHERE e.provider='stripe' AND e.provider_event_id=? AND e.provider_payment_id=?
			AND e.origin='stripe_sandbox' AND e.verified_signature AND e.stripe_account_id IS NULL
			AND e.event_type='payment_intent.succeeded' AND e.payment_status='succeeded'
			AND i.processing_state='needs_review' AND i.processing_reason='stripe_account_binding_mismatch'
			AND NOT EXISTS (SELECT 1 FROM stripe_delivery_conflicts c WHERE c.provider_event_id=e.id)
			FOR UPDATE OF i`, eventID, paymentID).Scan(&evidence)
		if row.Error != nil {
			return row.Error
		}
		if row.RowsAffected != 1 || evidence.ChargeID != charge.ID || evidence.Amount != charge.CapturedMinor || evidence.Currency != charge.Currency {
			return fmt.Errorf("authenticated capture does not match eligible quarantined evidence")
		}
		a, found, err := lockStripeAttempt(tx, paymentID)
		if err != nil {
			return err
		}
		if !found || !a.RequiresQuote || !a.QuoteMatches || a.PurchaseID != purchase || a.AccountID != account ||
			a.CaptureMinor != charge.CapturedMinor || a.Currency != charge.Currency {
			return ErrQuoteMismatch
		}
		var trusted bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM approved_quotes q
			JOIN trusted_merchants m ON m.merchant_id=q.merchant_id AND m.stripe_account_id=q.stripe_account_id
			WHERE q.purchase_id=? AND q.stripe_account_id=?)`, purchase, account).Scan(&trusted).Error; err != nil {
			return err
		}
		if !trusted {
			return ErrQuoteMismatch
		}
		var recovered bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM stripe_capture_recoveries
			WHERE provider_event_id=? AND purchase_id=? AND payment_id=? AND account_id=? AND charge_id=? AND amount_minor=? AND currency=?)`,
			evidence.ID, purchase, paymentID, account, charge.ID, charge.CapturedMinor, charge.Currency).Scan(&recovered).Error; err != nil || recovered {
			return err
		}
		if a.AttemptState != "pending" || a.PurchaseState != "pending" || a.RefundedMinor != 0 {
			return fmt.Errorf("capture recovery requires a pending purchase and payment attempt")
		}
		if err := tx.Exec(`INSERT INTO stripe_capture_recoveries (provider_event_id,purchase_id,payment_id,account_id,charge_id,amount_minor,currency)
			VALUES (?,?,?,?,?,?,?)`, evidence.ID, purchase, paymentID, account, charge.ID, charge.CapturedMinor, charge.Currency).Error; err != nil {
			return err
		}
		state, err := d.applyStripeEvent(tx, &stripeInboxEvent{ID: evidence.ID, Type: "payment_intent.succeeded", PaymentID: paymentID,
			PaymentStatus: charge.PaymentStatus, AccountID: account, ChargeID: charge.ID, Amount: charge.CapturedMinor, Currency: charge.Currency})
		if err != nil {
			return err
		}
		if state != "processed" {
			return fmt.Errorf("capture did not satisfy the managed settlement checks")
		}
		applied = true
		return nil
	})
	return applied && err == nil, err
}
