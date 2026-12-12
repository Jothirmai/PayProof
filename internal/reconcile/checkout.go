package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/telemetry"
)

// CheckoutSnapshot reads all four planes in one statement. Provider evidence
// comes from accepted signed observations, never from merchant ledger postings.
func CheckoutSnapshot(ctx context.Context, tx *sql.Tx, scope, principal, purchase uuid.UUID, reviewScope bool) (Evidence, map[string]string, error) {
	ctx, span := telemetry.Start(ctx, "agentpay.checkout_snapshot")
	defer span.End()
	var evidence Evidence
	var currency, ledgerCurrency, ledgerOrder, merchantState, providerState string
	var captured, ledgerRefunded int64
	var providerRefunded sql.NullInt64
	var disputed bool
	var observed, destinationObserved sql.NullTime
	var destinationActive sql.NullBool
	var delivered bool
	var chargesJSON, usageJSON []byte
	approval := &ApprovalEvidence{SingleUse: true, ExpectedUnits: 1, RevokeOnFullRefund: true}
	err := tx.QueryRowContext(ctx, `
		WITH bound AS (
			SELECT b.purchase_id,d.logical_purchase_id::text AS order_id,p.state,p.merchant_order_ref,
				(i.terms->>'max_total_minor')::bigint AS ceiling,i.terms->>'currency' AS currency,
				i.terms->>'stripe_account_id' AS account,r.provider_payment_id AS payment
			FROM at_checkout_bindings b
			JOIN at_payment_decisions d ON d.scope_id=b.scope_id AND d.grant_id=b.grant_id
			JOIN at_intent_snapshots i ON i.scope_id=d.scope_id AND i.id=d.intent_id
			JOIN at_approval_bindings a ON a.scope_id=d.scope_id AND a.id=d.approval_id
			JOIN purchases p ON p.id=b.purchase_id
			LEFT JOIN payment_requests r ON r.request_key=b.request_key
			WHERE b.scope_id=$1 AND b.purchase_id=$2 AND (d.controller_id=$3 OR $4)
		), signed AS (
			SELECT e.* FROM bound b JOIN provider_events e ON e.provider_payment_id=b.payment
				AND e.stripe_account_id=b.account JOIN inbox x ON x.provider_event_id=e.id
			WHERE e.provider='stripe' AND e.verified_signature AND e.origin='stripe_sandbox'
		), charges AS (
			SELECT DISTINCT ON (stripe_charge_id) id,stripe_charge_id,currency,amount_received_minor,received_at
			FROM signed WHERE event_type='payment_intent.succeeded' AND payment_status='succeeded'
				AND stripe_charge_id IS NOT NULL AND amount_received_minor>0
			ORDER BY stripe_charge_id,stripe_occurred_at DESC,received_at DESC,id DESC
		), refund_events AS (
			SELECT DISTINCT ON (e.provider_object_id) e.payment_status,e.object_amount_minor
			FROM signed e JOIN charges c ON c.stripe_charge_id=e.stripe_charge_id AND c.currency=e.currency
			WHERE e.event_type IN ('refund.created','refund.updated','refund.failed')
			ORDER BY e.provider_object_id,e.stripe_occurred_at DESC,e.received_at DESC,e.id DESC
		), disputes AS (
			SELECT DISTINCT ON (e.provider_object_id) e.payment_status FROM signed e
			WHERE e.event_type LIKE 'charge.dispute.%'
			ORDER BY e.provider_object_id,e.stripe_occurred_at DESC,e.received_at DESC,e.id DESC
		), destination AS (
			SELECT o.destination_active,o.observed_at FROM external_fulfillment_observations o
			JOIN external_fulfillment_jobs j ON j.effect_key=o.effect_key JOIN bound b USING(purchase_id)
		)
		SELECT statement_timestamp(),b.ceiling,b.currency,b.state,
			COALESCE((SELECT jsonb_agg(jsonb_build_object('id',c.stripe_charge_id,'order_id',b.order_id,
			  'currency',c.currency,'amount',c.amount_received_minor) ORDER BY c.stripe_charge_id) FROM charges c),'[]'::jsonb),
			(SELECT min(received_at) FROM charges),
			COALESCE((SELECT sum(l.amount_minor) FROM ledger_entries l WHERE l.purchase_id=b.purchase_id AND l.entry_type='capture'),0),
			COALESCE((SELECT -sum(l.amount_minor) FROM ledger_entries l WHERE l.purchase_id=b.purchase_id AND l.entry_type IN ('refund','refund_failure')),0),
			(SELECT sum(object_amount_minor) FILTER (WHERE payment_status='succeeded') FROM refund_events),
			EXISTS(SELECT 1 FROM disputes WHERE payment_status NOT IN ('won','warning_closed','prevented')),
			COALESCE((SELECT e.payment_status FROM signed e WHERE e.event_type LIKE 'payment_intent.%' AND e.payment_status IS NOT NULL
			  ORDER BY e.stripe_occurred_at DESC,e.received_at DESC,e.id DESC LIMIT 1),''),
			last_destination.destination_active,last_destination.observed_at,
			EXISTS(SELECT 1 FROM destination WHERE destination_active),b.order_id,b.merchant_order_ref,
			COALESCE((SELECT min(l.currency) FROM ledger_entries l WHERE l.purchase_id=b.purchase_id AND l.currency<>b.currency),b.currency),
			COALESCE((SELECT jsonb_agg(to_jsonb(u) ORDER BY u.request_id) FROM (
			  SELECT request_id,max(units) FILTER (WHERE plane='billing') AS billed,max(units) FILTER (WHERE plane='delivery') AS metered
			  FROM payproof_usage_observations WHERE scope_id=$1 AND purchase_id=b.purchase_id GROUP BY request_id ORDER BY request_id LIMIT 1001
			) u),'[]'::jsonb)
		FROM bound b LEFT JOIN LATERAL (SELECT * FROM destination ORDER BY observed_at DESC LIMIT 1) last_destination ON true`, scope, purchase, principal, reviewScope).Scan(&evidence.AsOf, &approval.MaxTotal, &currency,
		&merchantState, &chargesJSON, &observed, &captured, &ledgerRefunded, &providerRefunded, &disputed,
		&providerState, &destinationActive, &destinationObserved, &delivered, &evidence.PurchaseID, &ledgerOrder, &ledgerCurrency, &usageJSON)
	if err != nil {
		return Evidence{}, nil, err
	}
	var charges []Charge
	if err := json.Unmarshal(chargesJSON, &charges); err != nil {
		return Evidence{}, nil, err
	}
	approval.Currency = currency
	evidence.Approval = approval
	provenance := map[string]string{"approval": "human_approved_snapshot", "ledger": "merchant_event_ledger"}
	if err := json.Unmarshal(usageJSON, &evidence.Usage); err != nil {
		return Evidence{}, nil, err
	}
	if len(evidence.Usage) > 0 {
		provenance["usage"] = "separate_billing_and_delivery_observers"
	}
	var deadline time.Time
	if observed.Valid {
		deadline = observed.Time.Add(5 * time.Minute)
		// An older processing or failure observation cannot undo capture evidence.
		providerState = "succeeded"
		if providerRefunded.Valid && len(charges) == 1 && providerRefunded.Int64 == charges[0].Amount {
			providerState = "refunded"
		}
	}
	evidence.Ledger = &LedgerEvidence{OrderID: ledgerOrder, Currency: ledgerCurrency, Captured: captured, Refunded: &ledgerRefunded, State: merchantState, Deadline: deadline}
	if providerState != "" {
		evidence.Provider = &ProviderEvidence{Charges: charges, State: providerState, Disputed: disputed}
		if providerRefunded.Valid {
			evidence.Provider.Refunded = &providerRefunded.Int64
		}
		provenance["provider"] = "accepted_signed_event"
	}
	if destinationActive.Valid && (delivered || deadline.IsZero() || evidence.AsOf.Before(deadline) || !destinationObserved.Time.Before(deadline)) {
		evidence.Delivery = &DeliveryEvidence{EntitlementActive: &destinationActive.Bool, Deadline: deadline}
		if delivered {
			evidence.Delivery.Units = 1
		}
		provenance["delivery"] = "independent_reference_destination_observation"
	}
	return evidence, provenance, nil
}
