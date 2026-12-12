package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/trace"
)

func authorizePostCaptureFulfillment(tx *gorm.DB, purchase string) error {
	result := tx.Exec(`INSERT INTO post_capture_fulfillment_authorizations(purchase_id)
		SELECT purchase_id FROM verified_fulfillment_capture_evidence WHERE purchase_id=?`, purchase)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("ordinary fulfillment lacks authenticated capture evidence")
	}
	return nil
}

// ExternalGrantAuthorized is the reference destination's coordinator read-back.
func (d *DB) ExternalGrantAuthorized(ctx context.Context, key, purchase string) (bool, error) {
	var allowed bool
	err := d.WithContext(ctx).Raw(`SELECT EXISTS(
		SELECT 1 FROM external_fulfillment_jobs j JOIN post_capture_fulfillment_authorizations a USING(purchase_id)
		JOIN verified_fulfillment_capture_evidence v USING(purchase_id)
		JOIN active_local_entitlements e USING(purchase_id)
		WHERE j.effect_key=? AND j.purchase_id=? AND j.operation='grant'
		  AND j.effect_key='fulfillment:grant:'||j.purchase_id::text)`, key, purchase).Scan(&allowed).Error
	return allowed, err
}

func (d *DB) ExternalRestoreAuthorized(ctx context.Context, key, purchase string) (bool, error) {
	var allowed bool
	err := d.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM external_fulfillment_jobs j
		JOIN active_local_entitlements e USING(purchase_id) JOIN verified_fulfillment_capture_evidence v USING(purchase_id)
		WHERE j.effect_key=? AND j.purchase_id=? AND j.operation='restore' AND j.state='queued'
		AND NOT EXISTS(SELECT 1 FROM external_fulfillment_jobs n WHERE n.purchase_id=j.purchase_id AND n.operation='revoke_restored')
		AND j.effect_key='fulfillment:restore:'||j.purchase_id::text
		AND EXISTS (SELECT 1 FROM stripe_refund_failure_reconciliations r JOIN ledger_entries l
			ON l.purchase_id=r.purchase_id AND l.source='stripe' AND l.source_ref=r.refund_id AND l.entry_type='refund_failure' AND l.amount_minor=r.amount_minor
			WHERE r.purchase_id=j.purchase_id AND r.credit_id IS NOT NULL)
		AND (SELECT count(*) FROM external_fulfillment_jobs p WHERE p.purchase_id=j.purchase_id
		AND p.operation IN ('grant','reverse') AND p.state='completed' AND p.destination_verified_at IS NOT NULL)=2)`, key, purchase).Scan(&allowed).Error
	return allowed, err
}

func (d *DB) ExternalRestoredRevocationAuthorized(ctx context.Context, key, purchase string) (bool, error) {
	var allowed bool
	err := d.WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM external_fulfillment_jobs j JOIN purchases p ON p.id=j.purchase_id
		WHERE j.effect_key=? AND j.purchase_id=? AND j.operation='revoke_restored' AND j.state='queued'
		AND j.effect_key='fulfillment:revoke_restored:'||j.purchase_id::text
		AND (p.state='refunded' OR EXISTS(SELECT 1 FROM payment_attempts a JOIN stripe_disputes s ON s.payment_attempt_id=a.id WHERE a.purchase_id=p.id AND s.status='lost')))`, key, purchase).Scan(&allowed).Error
	return allowed, err
}

// OrdinaryFulfillmentTrace enumerates retained coordinator effects and their
// capture authorization. External jobs describe authorization to dispatch.
func (d *DB) OrdinaryFulfillmentTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	if _, err := uuid.Parse(purchase); err != nil {
		return nil, ErrQuoteMismatch
	}
	var rows []struct {
		Kind, Key, PaymentID, ApprovalID, Account, EventID, ProviderState string
		AuthorizedAt, EffectAt                                            *time.Time
		Valid                                                             bool
	}
	if err := d.WithContext(ctx).Raw(`
	WITH effects AS (
		SELECT 'receipt' AS kind,effect_key AS key,NULL::timestamptz AS effect_at FROM business_effects
			WHERE purchase_id=? AND effect_type='sandbox_receipt'
		UNION ALL SELECT 'entitlement','entitlement:'||purchase_id::text,granted_at FROM local_entitlements WHERE purchase_id=?
		UNION ALL SELECT 'item','entitlement-item:'||purchase_id::text||':'||item_id,NULL FROM local_entitlement_items WHERE purchase_id=?
		UNION ALL SELECT 'inventory','inventory:consume:'||purchase_id::text,NULL FROM inventory_reservations WHERE purchase_id=? AND status='consumed'
		UNION ALL SELECT 'external_grant',effect_key,NULL FROM external_fulfillment_jobs WHERE purchase_id=? AND operation='grant'
	)
	SELECT x.*,COALESCE(c.payment_id,'') AS payment_id,COALESCE(c.intent_id::text,'') AS approval_id,
		COALESCE(c.stripe_account_id,'') AS account,COALESCE(e.provider_event_id,'') AS event_id,
		COALESCE(e.payment_status,'') AS provider_state,a.authorized_at,(v.purchase_id IS NOT NULL) AS valid
	FROM effects x LEFT JOIN post_capture_fulfillment_authorizations a ON a.purchase_id=?
	LEFT JOIN single_use_capture_consumption c ON c.purchase_id=a.purchase_id
	LEFT JOIN provider_events e ON e.id=c.provider_event_id
	LEFT JOIN verified_fulfillment_capture_evidence v ON v.purchase_id=c.purchase_id
	ORDER BY x.kind,x.key`, purchase, purchase, purchase, purchase, purchase, purchase).Scan(&rows).Error; err != nil {
		return nil, err
	}
	recorder := trace.NewRecorder(purchase, false)
	events := make([]trace.Event, 0, len(rows))
	for _, r := range rows {
		payload, err := json.Marshal(map[string]any{"effect": r.Kind, "effect_key": r.Key, "approval_id": r.ApprovalID,
			"account": r.Account, "authorized_at": r.AuthorizedAt, "effect_at": r.EffectAt, "capture_valid": r.Valid,
			"mode": "post_capture", "provider_state": r.ProviderState})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: trace.EventOrdinaryFulfillment, Origin: trace.OriginMerchantObservation,
			LogicalPurchaseID: purchase, ProviderObjectRef: r.PaymentID, ProviderEventID: r.EventID, PayloadRedacted: payload, PayloadDigest: digest[:]})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}
