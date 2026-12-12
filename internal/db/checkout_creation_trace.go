package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/trace"
)

// CheckoutCreationTrace describes committed send claims and provider outcomes.
// A send claim does not establish that a request reached the provider.
func (d *DB) CheckoutCreationTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	if _, err := uuid.Parse(purchase); err != nil {
		return nil, ErrQuoteMismatch
	}
	var rows []struct {
		Phase, PaymentID, KeyHash, Account string
		Sources, WireRequest               string
		RecordedAt                         time.Time
	}
	if err := d.WithContext(ctx).Raw(`
		SELECT COALESCE(e.phase,'unobserved') AS phase,COALESCE(e.provider_payment_id,'') AS payment_id,
		       encode(sha256(convert_to(q.request_key,'UTF8')),'hex') AS key_hash,q.stripe_account_id AS account,
		       COALESCE(e.recorded_at,q.approved_at) AS recorded_at,COALESCE(v.field_sources::text,'null') AS sources,
		       COALESCE(encode(w.request_sha256,'hex'),'') AS wire_request
		FROM approved_quotes q LEFT JOIN checkout_creation_evidence e ON e.request_key=q.request_key
		LEFT JOIN managed_checkout_provenance v ON v.purchase_id=q.purchase_id
		LEFT JOIN managed_checkout_wire_evidence w ON w.purchase_id=q.purchase_id
		WHERE q.purchase_id=? ORDER BY e.sequence`, purchase).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: no managed quote", ErrQuoteMismatch)
	}
	recorder := trace.NewRecorder(purchase, false)
	var events []trace.Event
	for _, row := range rows {
		payload, err := json.Marshal(map[string]any{"key_sha256": row.KeyHash, "account": row.Account, "recorded_at": row.RecordedAt,
			"field_sources": json.RawMessage(row.Sources), "wire_request_sha256": row.WireRequest})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: trace.EventCheckoutRecovery, Status: row.Phase, Origin: trace.OriginMerchantObservation,
			LogicalPurchaseID: purchase, ProviderObjectRef: row.PaymentID, PayloadRedacted: payload, PayloadDigest: digest[:]})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

func (d *DB) ManagedStripeLifecycleTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	if _, err := uuid.Parse(purchase); err != nil {
		return nil, ErrQuoteMismatch
	}
	var rows []struct {
		Attempt, Payment, Account, PreviousState, State, EventID string
		CancellationObservation                                  string
		CancellationEffects                                      string
		RecordedAt                                               time.Time
		ProviderOccurredAt                                       *time.Time
		SignedCauseMatches                                       *bool
	}
	if err := d.WithContext(ctx).Raw(`SELECT a.id AS attempt,a.provider_payment_id AS payment,q.stripe_account_id AS account,
		COALESCE(e.previous_state,'') AS previous_state,COALESCE(e.state,'unobserved') AS state,
		COALESCE(e.recorded_at,q.approved_at) AS recorded_at,COALESCE(p.provider_event_id,'') AS event_id,
		p.stripe_occurred_at AS provider_occurred_at,COALESCE(o.id::text,'') AS cancellation_observation,
		CASE WHEN p.id IS NOT NULL THEN COALESCE(
			p.verified_signature AND p.provider='stripe' AND p.origin='stripe_sandbox' AND p.provider_payment_id=a.provider_payment_id
			AND p.currency=q.currency
			AND ((e.state='succeeded' AND p.event_type='payment_intent.succeeded' AND p.payment_status='succeeded')
			 OR (e.state='canceled' AND p.event_type='payment_intent.canceled' AND p.payment_status='canceled')
			 OR (e.state='payment_failed' AND p.event_type='payment_intent.payment_failed' AND p.payment_status='requires_payment_method'))
			AND (p.stripe_account_id=q.stripe_account_id OR (p.stripe_account_id IS NULL AND e.state='succeeded' AND EXISTS (
				SELECT 1 FROM stripe_capture_recoveries r WHERE r.provider_event_id=p.id AND r.purchase_id=q.purchase_id
				 AND r.payment_id=a.provider_payment_id AND r.account_id=q.stripe_account_id AND r.currency=q.currency
			))), false) END AS signed_cause_matches,
		CASE WHEN e.state='canceled' THEN jsonb_build_object(
			'authenticated', o.id IS NOT NULL OR COALESCE(p.verified_signature AND p.origin='stripe_sandbox'
				AND p.event_type='payment_intent.canceled' AND p.payment_status='canceled'
				AND p.provider_payment_id=a.provider_payment_id AND p.stripe_account_id=q.stripe_account_id, false),
			'held_reservations', (SELECT count(*) FROM inventory_reservations r WHERE r.purchase_id=a.purchase_id AND r.status='held'),
			'consumed_reservations', (SELECT count(*) FROM inventory_reservations r WHERE r.purchase_id=a.purchase_id AND r.status='consumed'),
			'receipts', (SELECT count(*) FROM business_effects b WHERE b.purchase_id=a.purchase_id AND b.effect_type='sandbox_receipt'),
			'entitlements', (SELECT count(*) FROM local_entitlements l WHERE l.purchase_id=a.purchase_id),
			'external_grants', (SELECT count(*) FROM external_fulfillment_jobs j
				WHERE j.purchase_id=a.purchase_id AND j.operation='grant' AND j.state<>'suppressed')
		)::text ELSE 'null' END AS cancellation_effects
		FROM approved_quotes q JOIN payment_attempts a ON a.purchase_id=q.purchase_id AND a.idempotency_key=q.request_key
		LEFT JOIN managed_stripe_state_evidence e ON e.attempt_id=a.id
		LEFT JOIN provider_events p ON p.id=e.provider_event_id
		LEFT JOIN inventory_cancellation_observations o ON o.attempt_id=a.id AND e.state='canceled'
		  AND e.provider_event_id IS NULL AND o.payment_id=a.provider_payment_id AND o.stripe_account_id=q.stripe_account_id
		  AND o.currency=q.currency AND o.authorized_minor=q.amount_minor AND o.observed_at<=e.recorded_at
		WHERE q.purchase_id=? AND a.provider='stripe' ORDER BY e.sequence`, purchase).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: no managed attempt", ErrQuoteMismatch)
	}
	recorder := trace.NewRecorder(purchase, false)
	var events []trace.Event
	for _, row := range rows {
		payload, err := json.Marshal(map[string]any{"attempt_id": row.Attempt, "account": row.Account, "previous_state": row.PreviousState, "recorded_at": row.RecordedAt,
			"authenticated_cancellation_observation": row.CancellationObservation, "signed_cause_matches": row.SignedCauseMatches,
			"cancellation_effects": json.RawMessage(row.CancellationEffects)})
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: trace.EventPaymentState, Status: row.State, Origin: trace.OriginMerchantObservation,
			ProviderEventID: row.EventID, ProviderOccurredAt: row.ProviderOccurredAt,
			LogicalPurchaseID: purchase, ProviderObjectRef: row.Payment, PayloadRedacted: payload, PayloadDigest: digest[:]})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}
