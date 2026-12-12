package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/trace"
)

type PurchaseQuiescence struct {
	State                                                                                   string
	Work, Review, Receipts, Held, UnresolvedEffects, NetMinor, CapturedMinor, RefundedMinor int64
	EntitlementGrants, PendingRefunds, OpenDisputes                                         int64
	Managed                                                                                 bool
}

// ObservePurchaseQuiescence reads a single local PostgreSQL snapshot. It does
// not assert that Stripe or an external destination has stopped sending work.
func (d *DB) ObservePurchaseQuiescence(ctx context.Context, purchase string) (PurchaseQuiescence, error) {
	var result PurchaseQuiescence
	if _, err := uuid.Parse(purchase); err != nil {
		return result, ErrQuoteMismatch
	}
	r := d.WithContext(ctx).Raw(`
        SELECT p.state,
          q.purchase_id IS NOT NULL AS managed,
          (SELECT count(*) FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
             WHERE i.processing_state IN ('queued','awaiting_capture') AND e.provider='stripe'
               AND EXISTS (SELECT 1 FROM payment_attempts a WHERE a.purchase_id=p.id AND a.provider=e.provider AND a.provider_payment_id=e.provider_payment_id)) AS work,
          (SELECT count(*) FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
             WHERE ((i.processing_state='needs_review' AND NOT EXISTS (SELECT 1 FROM stripe_capture_recoveries r WHERE r.provider_event_id=e.id AND r.purchase_id=p.id))
                      OR EXISTS (SELECT 1 FROM stripe_delivery_conflicts c WHERE c.provider_event_id=e.id)) AND e.provider='stripe'
               AND EXISTS (SELECT 1 FROM payment_attempts a WHERE a.purchase_id=p.id AND a.provider=e.provider AND a.provider_payment_id=e.provider_payment_id)) AS review,
          (SELECT count(*) FROM business_effects WHERE purchase_id=p.id AND effect_type='sandbox_receipt' AND state='completed') AS receipts,
          (SELECT count(*) FROM local_entitlements WHERE purchase_id=p.id) AS entitlement_grants,
          (SELECT count(*) FROM inventory_reservations WHERE purchase_id=p.id AND status='held') AS held,
          ((SELECT count(*) FROM compensation_jobs WHERE purchase_id=p.id AND state<>'completed')+
          (SELECT count(*) FROM external_fulfillment_jobs WHERE purchase_id=p.id
             AND (state IN ('queued','failed') OR (state='completed' AND destination_verified_at IS NULL)))) AS unresolved_effects,
          (SELECT COALESCE(sum(amount_minor),0) FROM ledger_entries WHERE purchase_id=p.id AND source='stripe') AS net_minor,
          (SELECT COALESCE(sum(amount_minor),0) FROM ledger_entries WHERE purchase_id=p.id AND source='stripe' AND entry_type='capture') AS captured_minor,
          (SELECT COALESCE(sum(refunded_minor),0) FROM payment_attempts WHERE purchase_id=p.id AND provider='stripe') AS refunded_minor,
          (SELECT count(*) FROM stripe_refunds r JOIN payment_attempts a ON a.id=r.payment_attempt_id
             WHERE a.purchase_id=p.id AND a.provider='stripe' AND r.state='pending') AS pending_refunds,
          (SELECT count(*) FROM stripe_disputes s JOIN payment_attempts a ON a.id=s.payment_attempt_id
             WHERE a.purchase_id=p.id AND a.provider='stripe' AND s.status NOT IN ('lost','won','warning_closed','prevented')) AS open_disputes
        FROM purchases p LEFT JOIN approved_quotes q ON q.purchase_id=p.id WHERE p.id=?
    `, purchase).Scan(&result)
	if r.Error != nil {
		return result, r.Error
	}
	if r.RowsAffected != 1 {
		return result, fmt.Errorf("purchase not found")
	}
	return result, nil
}

func (q PurchaseQuiescence) Satisfied() bool {
	if q.Work > 0 || q.Review > 0 || q.Held > 0 || q.UnresolvedEffects > 0 || q.PendingRefunds > 0 || q.OpenDisputes > 0 || q.Receipts > 1 {
		return false
	}
	switch q.State {
	case "succeeded", "partially_refunded", "refunded":
		return q.Receipts == 1 && (!q.Managed || (q.EntitlementGrants == 1 && q.CapturedMinor > 0 && q.RefundedMinor <= q.CapturedMinor &&
			q.NetMinor == q.CapturedMinor-q.RefundedMinor))
	case "canceled", "payment_failed":
		return q.Receipts == 0 && q.EntitlementGrants == 0 && q.CapturedMinor == 0 && q.RefundedMinor == 0 && q.NetMinor == 0
	default:
		return false
	}
}

// LedgerConsistencyTrace compares the ledger and settlement records in a
// shared local snapshot. It does not establish a Stripe delivery boundary.
func (d *DB) LedgerConsistencyTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	var payload []byte
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q, err := (&DB{DB: tx}).ObservePurchaseQuiescence(ctx, purchase)
		if err != nil {
			return err
		}
		if !q.Managed {
			return ErrQuoteMismatch
		}
		var settlement struct {
			Captured, Refunded                                    int64
			ReleasedReservations, EntitlementUnits, ReversedUnits int64
		}
		if err := tx.Raw(`SELECT
			COALESCE((SELECT amount_minor FROM verified_fulfillment_capture_evidence WHERE purchase_id=?),0) AS captured,
			COALESCE(sum(r.amount_minor) FILTER (WHERE r.state='succeeded'),0) AS refunded,
			(SELECT count(*) FROM inventory_reservations WHERE purchase_id=? AND status='released') AS released_reservations,
			COALESCE((SELECT quantity FROM local_entitlements WHERE purchase_id=?),0) AS entitlement_units,
			COALESCE((SELECT reversed_quantity FROM local_entitlements WHERE purchase_id=?),0) AS reversed_units
			FROM stripe_refunds r JOIN payment_attempts a ON a.id=r.payment_attempt_id
			WHERE a.purchase_id=? AND a.provider='stripe'`, purchase, purchase, purchase, purchase, purchase).Scan(&settlement).Error; err != nil {
			return err
		}
		drained := q.Work == 0 && q.Review == 0 && q.Held == 0 && q.UnresolvedEffects == 0 && q.PendingRefunds == 0 && q.OpenDisputes == 0
		switch q.State {
		case "succeeded", "partially_refunded", "refunded", "canceled", "payment_failed":
		default:
			drained = false
		}
		payload, err = json.Marshal(map[string]any{
			"purchase_state": q.State, "local_drained": drained, "captured_minor": settlement.Captured,
			"refunded_minor": settlement.Refunded, "ledger_captured_minor": q.CapturedMinor, "local_net_minor": q.NetMinor,
			"inbox_work": q.Work, "inbox_review": q.Review, "inventory_holds": q.Held,
			"unresolved_effects": q.UnresolvedEffects, "pending_refunds": q.PendingRefunds, "open_disputes": q.OpenDisputes,
			"released_reservations": settlement.ReleasedReservations, "entitlement_units": settlement.EntitlementUnits,
			"reversed_entitlement_units": settlement.ReversedUnits,
		})
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(payload)
	event, err := trace.NewRecorder(purchase, false).Record(trace.Event{
		EventType: trace.EventLedgerSnapshot, Origin: trace.OriginMerchantObservation,
		LogicalPurchaseID: purchase, PayloadRedacted: payload, PayloadDigest: digest[:],
	})
	if err != nil {
		return nil, err
	}
	return []trace.Event{event}, nil
}
