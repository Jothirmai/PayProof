package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/trace"
)

// DispatchExpiryTrace exports durable observations without inventing a send
// timestamp. A successful write observation is an upper bound on request start.
func (d *DB) DispatchExpiryTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	if _, err := uuid.Parse(purchase); err != nil {
		return nil, ErrQuoteMismatch
	}
	var approval struct {
		ID, CartHash, ApprovedBy, Account, Merchant, Currency, Fingerprint string
		ApprovedAt                                                         time.Time
		AmountMinor                                                        int64
		CartValid                                                          bool
	}
	if err := d.WithContext(ctx).Raw(`
		SELECT c.intent_id AS id, encode(s.cart_hash,'hex') AS cart_hash,q.approved_by,q.approved_at,
		       q.stripe_account_id AS account,q.merchant_id AS merchant,q.currency,q.amount_minor,
		       q.request_fingerprint AS fingerprint,approved_cart_is_valid(q.purchase_id) AS cart_valid
		FROM quote_approval_claims c JOIN approved_quotes q USING(purchase_id)
		JOIN approved_cart_seals s USING(purchase_id) WHERE c.purchase_id=?`, purchase).Scan(&approval).Error; err != nil {
		return nil, err
	}
	var rows []struct {
		Operation, PaymentID, AttemptID, Phase, DispatchFingerprint, TransportProvenance string
		RequestKeyDigest                                                                 string
		DispatchAmountMinor                                                              int64
		ApprovalIssuedAt, DeadlineAt, RecordedAt                                         time.Time
	}
	err := d.WithContext(ctx).Raw(`
		SELECT d.operation,d.payment_id,'' AS attempt_id,
		CASE WHEN (e.evidence_basis='historical_quote' OR e.purchase_id IS NULL) AND NOT EXISTS (SELECT 1 FROM payment_dispatch_expiry_journal j WHERE j.request_key=d.request_key)
		THEN 'historical_unknown' ELSE 'prepared' END AS phase,e.issued_at AS approval_issued_at,e.deadline_at,d.dispatched_at AS recorded_at,
		d.quote_fingerprint AS dispatch_fingerprint,'null' AS transport_provenance,
		encode(sha256(convert_to(d.request_key,'UTF8')),'hex') AS request_key_digest,d.amount_minor AS dispatch_amount_minor
		FROM approved_payment_dispatches d LEFT JOIN approved_payment_expiry e USING(purchase_id)
		WHERE d.purchase_id=?
		UNION ALL
		SELECT j.operation,j.payment_id,j.attempt_id::text,j.phase,j.approval_issued_at,j.deadline_at,j.recorded_at,
		COALESCE(d.quote_fingerprint,''),COALESCE(j.transport_provenance::text,'null'),
		encode(sha256(convert_to(j.request_key,'UTF8')),'hex'),COALESCE(d.amount_minor,0) FROM payment_dispatch_expiry_journal j
		LEFT JOIN approved_payment_dispatches d ON d.request_key=j.request_key AND d.purchase_id=j.purchase_id
			AND d.operation=j.operation AND d.payment_id=j.payment_id WHERE j.purchase_id=?
		UNION ALL
		SELECT 'confirm','','','revoked',NULL,NULL,v.recorded_at,'','null','',0
		FROM managed_revocation_evidence v JOIN purchases p ON p.intent_id=v.intent_id WHERE p.id=?
		UNION ALL
		SELECT 'confirm','','','claim_accepted',NULL,NULL,q.approved_at,'','null','',0
		FROM quote_approval_claims c JOIN approved_quotes q USING(purchase_id) WHERE c.purchase_id=?
		UNION ALL
		SELECT 'confirm','','','replay_rejected',NULL,NULL,r.recorded_at,'',
		       jsonb_build_object('rejected_purchase_id',r.rejected_purchase_id,'rejected_key_sha256',encode(r.rejected_key_hash,'hex'))::text,'',0
		FROM managed_approval_replay_evidence r WHERE r.winning_purchase_id=?
		ORDER BY recorded_at,operation,phase`, purchase, purchase, purchase, purchase, purchase).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	recorder := trace.NewRecorder(purchase, false)
	events := make([]trace.Event, 0, len(rows))
	for _, row := range rows {
		kind := trace.EventPaymentConfirm
		if row.Operation == "capture" {
			kind = trace.EventPaymentCapture
		}
		if row.Phase == "revoked" {
			kind = trace.EventApprovalRevoked
		}
		if row.Phase == "claim_accepted" || row.Phase == "replay_rejected" {
			kind = trace.EventApprovalReplay
		}
		payload, err := json.Marshal(map[string]any{"phase": row.Phase, "attempt_id": row.AttemptID, "approval_issued_at": row.ApprovalIssuedAt,
			"deadline_at": row.DeadlineAt, "observed_at": row.RecordedAt,
			"approval_id": approval.ID, "approved_cart_hash": approval.CartHash, "approved_by": approval.ApprovedBy,
			"quote_approved_at": approval.ApprovedAt, "account": approval.Account, "merchant": approval.Merchant,
			"currency": approval.Currency, "approved_amount_minor": approval.AmountMinor, "cart_valid": approval.CartValid,
			"quote_fingerprint": approval.Fingerprint, "dispatch_fingerprint": row.DispatchFingerprint,
			"request_key_sha256": row.RequestKeyDigest, "dispatch_amount_minor": row.DispatchAmountMinor,
			"transport_provenance": json.RawMessage(row.TransportProvenance)})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: kind, Origin: trace.OriginMerchantObservation,
			LogicalPurchaseID: purchase, ProviderObjectRef: row.PaymentID, PayloadRedacted: payload, PayloadDigest: digest[:]})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}
