package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/trace"
)

func recordSingleUseCapture(tx *gorm.DB, a stripeAttempt, e *stripeInboxEvent, first bool) (string, error) {
	if e.ID == "" || e.ChargeID == "" {
		return reviewStripeEvent(e, "single_use_capture_evidence_missing")
	}
	if first {
		r := tx.Exec(`INSERT INTO single_use_capture_consumption
			(intent_id,purchase_id,stripe_account_id,payment_id,charge_id,capture_request_key,amount_minor,currency,provider_event_id)
			SELECT c.intent_id,c.purchase_id,?,?,?,d.request_key,?,?,? FROM quote_approval_claims c
			JOIN approved_quotes q ON q.purchase_id=c.purchase_id
			JOIN approved_payment_dispatches d ON d.purchase_id=c.purchase_id AND d.operation='capture'
			AND d.payment_id=? AND d.amount_minor=? AND d.quote_fingerprint=q.request_fingerprint
			WHERE c.purchase_id=? AND q.stripe_account_id=? AND q.currency=?
			AND (q.request_key NOT LIKE 'payproof-checkout-%' OR EXISTS (
				SELECT 1 FROM payment_dispatch_expiry_journal j WHERE j.purchase_id=d.purchase_id
				AND j.operation=d.operation AND j.payment_id=d.payment_id AND j.request_key=d.request_key AND j.phase='transport_gate'))
			ON CONFLICT DO NOTHING`, e.AccountID, e.PaymentID, e.ChargeID, e.Amount, e.Currency, e.ID, e.PaymentID, e.Amount, a.PurchaseID, e.AccountID, e.Currency)
		if r.Error != nil {
			return "", r.Error
		}
		if r.RowsAffected == 1 {
			return "processed", nil
		}
		return reviewStripeEvent(e, "single_use_consumption_conflict")
	}
	var matches bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM single_use_capture_consumption WHERE purchase_id=? AND stripe_account_id=?
		AND payment_id=? AND charge_id=? AND amount_minor=? AND currency=?)`, a.PurchaseID, e.AccountID, e.PaymentID, e.ChargeID, e.Amount, e.Currency).Scan(&matches).Error; err != nil {
		return "", err
	}
	if matches {
		return "processed", nil
	}
	return reviewStripeEvent(e, "single_use_consumption_unverified_or_conflicting")
}

func (d *DB) SingleUseCaptureTrace(ctx context.Context, intent string) ([]trace.Event, error) {
	if _, err := uuid.Parse(intent); err != nil {
		return nil, ErrQuoteMismatch
	}
	var rows []struct{ ApprovalID, PurchaseID, Account, PaymentID, EvidenceID, State string }
	if err := d.WithContext(ctx).Raw(`SELECT intent_id AS approval_id,purchase_id,stripe_account_id AS account,payment_id,
		provider_event_id::text AS evidence_id,'captured' AS state FROM single_use_capture_consumption WHERE intent_id=?
		UNION ALL SELECT intent_id,purchase_id,'','','','unverified' FROM single_use_capture_unverified WHERE intent_id=?`, intent, intent).Scan(&rows).Error; err != nil {
		return nil, err
	}
	recorder := trace.NewRecorder(intent, false)
	var events []trace.Event
	for _, row := range rows {
		payload, err := json.Marshal(map[string]any{"approval_id": row.ApprovalID, "reuse_allowed": false, "account": row.Account, "payment_id": row.PaymentID, "evidence_id": row.EvidenceID, "state": row.State})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: trace.EventApprovalConsumed, Origin: trace.OriginMerchantObservation, IntentID: intent,
			LogicalPurchaseID: row.PurchaseID, ProviderObjectRef: row.PaymentID, PayloadDigest: digest[:], PayloadRedacted: payload})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}
