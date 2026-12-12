package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/trace"
)

// ProvisionalGrantTrace compares the retained grant with its dispatch evidence.
// A legacy effect without an authorization stays visible as missing evidence.
func (d *DB) ProvisionalGrantTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	if _, err := uuid.Parse(purchase); err != nil {
		return nil, ErrQuoteMismatch
	}
	var rows []struct {
		ApprovalID, PaymentID, Account, AttemptID, ProviderState, SafeMode, Effect, Destination, EffectKey string
		AuthorizedAt, ConfirmedAt                                                                          *time.Time
		BindingsValid                                                                                      bool
	}
	if err := d.WithContext(ctx).Raw(`
		SELECT COALESCE(g.approval_id::text,'') AS approval_id,COALESCE(g.payment_id,'') AS payment_id,
			COALESCE(g.stripe_account_id,'') AS account,COALESCE(g.dispatch_attempt_id::text,'') AS attempt_id,
			COALESCE(g.provider_state,'') AS provider_state,COALESCE(g.safe_mode,'') AS safe_mode,
			COALESCE(g.effect,'') AS effect,COALESCE(g.destination,'') AS destination,COALESCE(g.effect_key,'') AS effect_key,
			g.authorized_at,j.recorded_at AS confirmed_at,
			COALESCE(c.intent_id=g.approval_id AND q.stripe_account_id=g.stripe_account_id AND
				g.currency=q.currency AND g.authorized_minor=q.amount_minor AND
				j.purchase_id=e.purchase_id AND j.operation='confirm' AND j.stripe_account_id=g.stripe_account_id
				AND j.payment_id=g.payment_id AND d.payment_id=g.payment_id AND d.request_key=j.request_key
				AND d.amount_minor=q.amount_minor AND d.quote_fingerprint=q.request_fingerprint
				AND (g.safe_mode<>'operator_sandbox_debit_processing' OR EXISTS(SELECT 1 FROM provider_events v
					WHERE v.provider='stripe' AND v.origin='stripe_sandbox' AND v.verified_signature
					AND v.stripe_account_id=g.stripe_account_id AND v.provider_payment_id=g.payment_id AND v.currency=g.currency
					AND v.object_amount_minor=g.authorized_minor AND v.event_type='payment_intent.processing' AND v.payment_status='processing'))
				AND approved_cart_is_valid(e.purchase_id),false) AS bindings_valid
		FROM reference_external_entitlements e
		LEFT JOIN provisional_grant_authorizations g USING(purchase_id)
		LEFT JOIN approved_quotes q USING(purchase_id)
		LEFT JOIN quote_approval_claims c USING(purchase_id)
		LEFT JOIN approved_payment_dispatches d ON d.purchase_id=e.purchase_id AND d.operation='confirm'
		LEFT JOIN payment_dispatch_expiry_journal j ON j.attempt_id=g.dispatch_attempt_id AND j.phase=g.dispatch_phase
		WHERE e.purchase_id=?`, purchase).Scan(&rows).Error; err != nil {
		return nil, err
	}
	recorder := trace.NewRecorder(purchase, false)
	events := make([]trace.Event, 0, len(rows))
	for _, row := range rows {
		payload, err := json.Marshal(map[string]any{"approval_id": row.ApprovalID, "account": row.Account, "dispatch_attempt_id": row.AttemptID,
			"provider_state": row.ProviderState, "safe_mode": row.SafeMode, "effect": row.Effect, "destination": row.Destination,
			"effect_key": row.EffectKey, "authorized_at": row.AuthorizedAt, "confirmed_at": row.ConfirmedAt, "bindings_valid": row.BindingsValid})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: trace.EventProvisionalGrant, Origin: trace.OriginMerchantObservation,
			LogicalPurchaseID: purchase, ProviderObjectRef: row.PaymentID, PayloadRedacted: payload, PayloadDigest: digest[:]})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}
