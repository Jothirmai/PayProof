package db

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/telemetry"
)

type stripeInboxEvent struct {
	ID, EventID, Type, PaymentID, ObjectID, PaymentStatus, Currency, AccountID string
	ChargeID                                                                   string
	OccurredAt                                                                 time.Time
	Reason                                                                     string
	Amount, ObjectAmount                                                       int64
}

type stripeAttempt struct {
	ID, PurchaseID, AttemptState, PurchaseState, Currency, IntentCurrency, AccountID string
	AmountMinor, RefundedMinor, IntentMaxMinor                                       int64
	RequiresQuote, QuoteMatches                                                      bool
	ChargeID                                                                         string
	CaptureMinor, UnitPriceMinor                                                     int64
	ComponentsMinor                                                                  int64
}

// ProcessStripeInbox applies one authenticated sandbox event atomically.
func (d *DB) ProcessStripeInbox(ctx context.Context) (bool, error) {
	return d.processStripeInbox(ctx, nil)
}

// The callback is passed only by database tests. Production entry points never install it.
func (d *DB) processStripeInbox(ctx context.Context, boundary func(string) error) (bool, error) {
	processed := false
	var event stripeInboxEvent
	var state string
	var endTrace func()
	defer func() {
		if endTrace != nil {
			endTrace()
		}
	}()
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		selected := tx.Raw(`
            SELECT e.id, e.provider_event_id AS event_id, COALESCE(e.event_type, '') AS type,
              COALESCE(e.provider_payment_id, '') AS payment_id,
              COALESCE(e.provider_object_id, '') AS object_id,
              COALESCE(e.payment_status, '') AS payment_status,
              COALESCE(e.amount_received_minor, 0) AS amount,
              COALESCE(e.object_amount_minor, 0) AS object_amount,
              COALESCE(e.currency, '') AS currency, COALESCE(e.stripe_account_id, '') AS account_id,
 COALESCE(e.stripe_charge_id,'') AS charge_id, COALESCE(e.stripe_occurred_at,e.received_at) AS occurred_at
            FROM inbox i JOIN provider_events e ON e.id = i.provider_event_id
            WHERE e.provider = 'stripe' AND e.origin = 'stripe_sandbox' AND e.verified_signature
              AND (i.classification_retry_at IS NULL OR i.classification_retry_at<=clock_timestamp())
              AND (i.processing_state = 'queued' OR (i.processing_state = 'awaiting_capture' AND EXISTS (
                SELECT 1 FROM payment_attempts a WHERE a.provider = 'stripe'
                AND a.provider_payment_id = e.provider_payment_id AND a.state IN ('succeeded', 'canceled')
              )))
            ORDER BY e.received_at, e.id LIMIT 1 FOR UPDATE OF i SKIP LOCKED
        `).Scan(&event)
		if selected.Error != nil || selected.RowsAffected == 0 {
			return selected.Error
		}
		_, span := telemetry.Start(ctx, "stripe.inbox.process")
		endTrace = func() { span.End() }
		telemetry.InboxCorrelation(span, event.EventID)
		var err error
		state, err = d.applyStripeEvent(tx, &event)
		if err != nil {
			return err
		}
		if err := tx.Exec(`
            UPDATE inbox SET processing_state = ?, processing_reason = NULLIF(?, ''), attempt_count = attempt_count + 1, updated_at = now(),
              classification_retry_at=CASE WHEN ? IN ('refund_classification_unavailable','refund_failure_evidence_unavailable','provisional_failure_read_unavailable', 'dispute_order_read_unavailable', 'dispute_terminal_unresolved', 'checkout_binding_pending') THEN clock_timestamp()+interval '15 seconds' END
            WHERE provider_event_id = ?
        `, state, event.Reason, event.Reason, event.ID).Error; err != nil {
			return err
		}
		processed = true
		if boundary != nil {
			return boundary("before_commit")
		}
		return nil
	})
	if processed && err == nil {
		slog.Info("stripe inbox committed", "event_id", event.EventID, "event_type", event.Type,
			"inbox_status", state, "reason", event.Reason)
		if boundary != nil {
			err = boundary("after_commit")
		}
	}
	return processed && err == nil, err
}

func (d *DB) applyStripeEvent(tx *gorm.DB, e *stripeInboxEvent) (string, error) {
	allowFixtures := d.allowSandboxFixtures
	amount := e.ObjectAmount
	switch e.Type {
	case "payment_intent.succeeded":
		if e.PaymentStatus != "succeeded" {
			return reviewStripeEvent(e, "unexpected_success_status")
		}
		amount = e.Amount
	case "payment_intent.payment_failed":
		if e.PaymentStatus != "requires_payment_method" {
			return reviewStripeEvent(e, "unexpected_failure_status")
		}
	case "payment_intent.canceled":
		if e.PaymentStatus != "canceled" {
			return reviewStripeEvent(e, "unexpected_cancellation_status")
		}
	case "charge.dispute.created", "charge.dispute.updated", "charge.dispute.closed":
		return d.applyStripeDispute(tx, e)
	case "refund.created", "refund.updated", "refund.failed":
		return d.applyStripeRefund(tx, e)
	default:
		return "ignored", nil
	}
	a, found, err := lockStripeAttempt(tx, e.PaymentID)
	if err != nil {
		return "", err
	}
	if !found {
		var pending bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM payment_requests r JOIN approved_quotes q USING(request_key)
			WHERE r.provider_payment_id=? AND r.creation_state='provider_confirmed' AND q.stripe_account_id=? AND q.currency=?
			AND NOT EXISTS (SELECT 1 FROM payment_attempts a WHERE a.provider='stripe' AND a.provider_payment_id=r.provider_payment_id))`,
			e.PaymentID, e.AccountID, e.Currency).Scan(&pending).Error; err != nil {
			return "", err
		}
		if pending {
			e.Reason = "checkout_binding_pending"
			return "queued", nil
		}
		return reviewStripeEvent(e, "payment_attempt_missing_or_ambiguous")
	}
	if !a.RequiresQuote && !allowFixtures {
		return reviewStripeEvent(e, "managed_quote_required")
	}
	if a.RequiresQuote && !a.QuoteMatches {
		return reviewStripeEvent(e, "approved_quote_binding_mismatch")
	}
	if e.AccountID != a.AccountID {
		return reviewStripeEvent(e, "stripe_account_binding_mismatch")
	}
	expected := a.AmountMinor
	if a.RequiresQuote && e.Type == "payment_intent.succeeded" {
		if a.CaptureMinor <= 0 || a.CaptureMinor > a.AmountMinor {
			return reviewStripeEvent(e, "quote_capture_not_authorized")
		}
		expected = a.CaptureMinor
	}
	if amount <= 0 || amount != expected {
		return reviewStripeEvent(e, "payment_amount_missing_or_mismatch")
	}
	if e.Currency != a.Currency {
		return reviewStripeEvent(e, "payment_currency_mismatch")
	}
	if a.AmountMinor > a.IntentMaxMinor || a.Currency != a.IntentCurrency {
		return reviewStripeEvent(e, "payment_intent_binding_mismatch")
	}
	switch a.AttemptState {
	case "canceled":
		if e.Type == "payment_intent.canceled" || e.Type == "payment_intent.payment_failed" {
			return "processed", nil
		}
		return reviewStripeEvent(e, "success_after_cancellation")
	case "succeeded":
		if e.Type == "payment_intent.canceled" {
			return reviewStripeEvent(e, "cancellation_after_capture")
		}
		if a.RequiresQuote && e.Type == "payment_intent.succeeded" {
			status, err := recordSingleUseCapture(tx, a, e, false)
			return status, err
		}
		// Repeated success and late failure leave the terminal attempt intact.
		return "processed", nil
	case "pending", "processing", "payment_failed":
	default:
		return reviewStripeEvent(e, "illegal_attempt_transition")
	}
	switch a.PurchaseState {
	case "pending", "processing", "payment_failed":
	default:
		return reviewStripeEvent(e, "illegal_purchase_transition")
	}
	switch e.Type {
	case "payment_intent.payment_failed", "payment_intent.canceled":
		if a.RequiresQuote {
			// A retryable failure snapshot does not resolve a later capture
			// authorization. Releasing the hold here makes success settlement
			// depend on the order in which those two snapshots are delivered.
			if e.Type == "payment_intent.payment_failed" && a.CaptureMinor > 0 {
				return "ignored", nil
			}
			if e.Type == "payment_intent.payment_failed" {
				if state, err := d.authenticateProvisionalFailure(tx, e, a); state != "" || err != nil {
					return state, err
				}
			}
			if err := releaseLocalInventory(tx, a.PurchaseID); err != nil {
				return "", err
			}
			if err := enqueueCompensation(tx, a.PurchaseID); err != nil {
				return "", err
			}
		}
		target := "payment_failed"
		if e.Type == "payment_intent.canceled" {
			target = "canceled"
		}
		return "processed", setStripePaymentState(tx, a, target, e.ID)
	}
	if a.RequiresQuote {
		lines, err := loadQuoteLines(tx, a.PurchaseID)
		if err != nil {
			return "", err
		}
		allocation, err := allocateApprovedCapture(lines, e.Amount, a.AmountMinor, a.ComponentsMinor)
		if err != nil {
			return reviewStripeEvent(e, "capture_cart_allocation_mismatch")
		}
		if status, err := recordSingleUseCapture(tx, a, e, true); err != nil || status != "processed" {
			return status, err
		}
		if err := authorizePostCaptureFulfillment(tx, a.PurchaseID); err != nil {
			return "", err
		}
		if err := consumeLocalInventory(tx, a.PurchaseID, lines, allocation); err != nil {
			return "", err
		}
		if err := enqueueExternalFulfillment(tx, a.PurchaseID, "grant"); err != nil {
			return "", err
		}

		if err := appendStripeLedger(tx, a, "capture", e.PaymentID, e.Amount); err != nil {
			return "", err
		}
		if err := settleReusableGrant(tx, a.PurchaseID, e.Amount); err != nil {
			return "", err
		}
	}
	if e.ChargeID != "" {
		if err := tx.Exec("UPDATE payment_attempts SET stripe_charge_id=? WHERE id=?", e.ChargeID, a.ID).Error; err != nil {
			return "", err
		}
	}
	if err := setStripePaymentState(tx, a, "succeeded", e.ID); err != nil {
		return "", err
	}

	return "processed", tx.Exec(`
        INSERT INTO business_effects (id, purchase_id, effect_type, effect_key, state)
        VALUES (?, ?, 'sandbox_receipt', 'purchase_receipt', 'completed')
        ON CONFLICT (purchase_id, effect_type, effect_key) DO NOTHING
    `, uuid.NewString(), a.PurchaseID).Error
}

func lockStripeAttempt(tx *gorm.DB, paymentID string) (stripeAttempt, bool, error) {
	if paymentID == "" {
		return stripeAttempt{}, false, nil
	}
	var matches []stripeAttempt
	err := tx.Raw(`
        SELECT a.id, a.purchase_id, a.state AS attempt_state, p.state AS purchase_state,
            a.amount_minor, a.currency, a.refunded_minor,
            intent.max_total_minor AS intent_max_minor, intent.currency AS intent_currency, COALESCE(intent.stripe_account_id, '') AS account_id,
            COALESCE(a.stripe_charge_id,'') AS charge_id,
            (q.purchase_id IS NOT NULL OR m.merchant_id IS NOT NULL) AS requires_quote,
            COALESCE((SELECT dispatch.amount_minor FROM approved_payment_dispatches dispatch
                WHERE dispatch.purchase_id=p.id AND dispatch.operation='capture'
                  AND dispatch.payment_id=a.provider_payment_id AND dispatch.quote_fingerprint=q.request_fingerprint
                  AND (EXISTS (SELECT 1 FROM approved_payment_expiry e WHERE e.purchase_id=p.id AND e.evidence_basis='historical_quote')
                    OR EXISTS (SELECT 1 FROM payment_dispatch_expiry_journal j WHERE j.purchase_id=p.id AND j.payment_id=a.provider_payment_id
                       AND j.request_key=dispatch.request_key AND j.phase='transport_gate'))),0) AS capture_minor,
            COALESCE(q.unit_price_minor,0) AS unit_price_minor,
            COALESCE(q.tax_minor+q.shipping_minor+q.fees_minor,0) AS components_minor,
            COALESCE(claim.intent_id IS NOT NULL AND q.merchant_id = intent.merchant_id AND q.stripe_account_id = intent.stripe_account_id
                AND m.stripe_account_id = q.stripe_account_id AND approved_cart_is_valid(p.id)
                AND cart_respects_intent_products(p.id,intent.id)
                AND q.amount_minor = a.amount_minor AND q.currency = a.currency AND q.request_key = a.idempotency_key
                AND requests.provider_payment_id = a.provider_payment_id, false) AS quote_matches
        FROM payment_attempts a JOIN purchases p ON p.id = a.purchase_id
        JOIN intents intent ON intent.id = p.intent_id
        LEFT JOIN quote_approval_claims claim ON claim.intent_id=intent.id AND claim.purchase_id=p.id
        LEFT JOIN trusted_merchants m ON m.merchant_id = intent.merchant_id
        LEFT JOIN approved_quotes q ON q.purchase_id = p.id
        LEFT JOIN payment_requests requests ON requests.request_key = q.request_key
        WHERE a.provider = 'stripe' AND a.provider_payment_id = ?
        ORDER BY a.id LIMIT 2 FOR UPDATE OF p, a, intent
    `, paymentID).Scan(&matches).Error
	if err != nil || len(matches) != 1 {
		return stripeAttempt{}, false, err
	}
	return matches[0], true, nil
}

func setStripePaymentState(tx *gorm.DB, a stripeAttempt, state, eventID string) error {
	if a.RequiresQuote {
		if err := tx.Exec("SELECT set_config('intentguard.stripe_transition_event',?,true)", eventID).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec("UPDATE payment_attempts SET state = ? WHERE id = ?", state, a.ID).Error; err != nil {
		return err
	}
	return tx.Exec("UPDATE purchases SET state = ? WHERE id = ?", state, a.PurchaseID).Error
}

func (d *DB) applyStripeRefund(tx *gorm.DB, e *stripeInboxEvent) (string, error) {
	if e.ObjectID == "" || e.ObjectAmount <= 0 {
		return reviewStripeEvent(e, "refund_id_or_amount_missing")
	}
	state := e.PaymentStatus
	if e.Type == "refund.failed" && state != "failed" {
		return reviewStripeEvent(e, "unexpected_refund_failure_status")
	}
	switch state {
	case "pending", "requires_action":
		state = "pending"
	case "succeeded", "failed", "canceled":
	default:
		return reviewStripeEvent(e, "unsupported_refund_status")
	}
	a, found, err := lockStripeAttempt(tx, e.PaymentID)
	if err != nil {
		return "", err
	}
	if !found || e.Currency != a.Currency || e.ObjectAmount > a.AmountMinor {
		return reviewStripeEvent(e, "refund_payment_or_amount_mismatch")
	}
	if !a.RequiresQuote && !d.allowSandboxFixtures {
		return reviewStripeEvent(e, "managed_quote_required")
	}
	if a.RequiresQuote && !a.QuoteMatches {
		return reviewStripeEvent(e, "approved_quote_binding_mismatch")
	}
	if e.AccountID != a.AccountID {
		return reviewStripeEvent(e, "stripe_account_binding_mismatch")
	}
	if a.AttemptState != "succeeded" {
		switch a.AttemptState {
		case "pending", "processing", "payment_failed":
			return "awaiting_capture", nil
		default:
			return reviewStripeEvent(e, "refund_attempt_state_invalid")
		}
	}
	if a.PurchaseState != "succeeded" && a.PurchaseState != "partially_refunded" && a.PurchaseState != "refunded" {
		return reviewStripeEvent(e, "refund_purchase_state_invalid")
	}
	// Newly verified Stripe refunds carry a charge. Older inbox rows may lack
	// it, but an explicitly different charge must never affect this settlement.
	if a.RequiresQuote && e.ChargeID != "" && e.ChargeID != a.ChargeID {
		return reviewStripeEvent(e, "refund_charge_binding_mismatch")
	}
	if a.RequiresQuote && a.CaptureMinor < a.AmountMinor {
		if disposition, err := d.classifyPartialCaptureRefund(tx, e, a, state); err != nil || disposition != "" {
			return disposition, err
		}
	}

	// The refund ID is unique even when contradictory events claim different payments.
	insert := tx.Exec(`
        INSERT INTO stripe_refunds (provider_refund_id, payment_attempt_id, amount_minor, currency, state)
        VALUES (?, ?, ?, ?, 'pending') ON CONFLICT DO NOTHING
    `, e.ObjectID, a.ID, e.ObjectAmount, e.Currency)
	if insert.Error != nil {
		return "", insert.Error
	}
	var prior struct {
		PaymentAttemptID, Currency, State string
		AmountMinor                       int64
	}
	if err := tx.Raw(`
        SELECT payment_attempt_id, currency, state, amount_minor FROM stripe_refunds
        WHERE provider_refund_id = ? FOR UPDATE
    `, e.ObjectID).Scan(&prior).Error; err != nil {
		return "", err
	}
	if prior.PaymentAttemptID != a.ID || prior.Currency != e.Currency || prior.AmountMinor != e.ObjectAmount {
		return reviewStripeEvent(e, "refund_identity_conflict")
	}
	if a.RequiresQuote && state == "failed" && (prior.State == "pending" || prior.State == "succeeded") {
		if disposition, err := d.applyStripeRefundFailure(tx, e, a, prior.State); disposition != "" || err != nil {
			return disposition, err
		}
	}
	if a.RequiresQuote && prior.State == "failed" && state == "succeeded" {
		var corroborated bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM stripe_refund_failure_reconciliations WHERE refund_id=?)", e.ObjectID).Scan(&corroborated).Error; err != nil {
			return "", err
		}
		if corroborated {
			return "processed", nil
		}
	}
	if prior.State != "pending" {
		if prior.State == state || state == "pending" {
			return "processed", nil
		}
		return reviewStripeEvent(e, "refund_terminal_conflict")
	}
	if state == "succeeded" {
		captured := a.AmountMinor
		if a.RequiresQuote {
			captured = a.CaptureMinor
		}
		if e.ObjectAmount > captured-a.RefundedMinor {
			if insert.RowsAffected == 1 {
				if err := tx.Exec("DELETE FROM stripe_refunds WHERE provider_refund_id = ?", e.ObjectID).Error; err != nil {
					return "", err
				}
			}
			return reviewStripeEvent(e, "refund_exceeds_capture")
		}
		if a.RequiresQuote {
			if err := appendStripeLedger(tx, a, "refund", e.ObjectID, -e.ObjectAmount); err != nil {
				return "", err
			}
		}
		total := a.RefundedMinor + e.ObjectAmount
		purchaseState := "partially_refunded"
		if a.RequiresQuote {
			if err := reverseRefundedUnits(tx, a.PurchaseID, total); err != nil {
				return "", err
			}
		}
		if total == captured {
			purchaseState = "refunded"
			if err := enqueueExternalFulfillment(tx, a.PurchaseID, "reverse"); err != nil {
				return "", err
			}

			if err := enqueueCompensation(tx, a.PurchaseID); err != nil {
				return "", err
			}
		}
		if err := tx.Exec("UPDATE payment_attempts SET refunded_minor = ? WHERE id = ?", total, a.ID).Error; err != nil {
			return "", err
		}
		if err := tx.Exec("UPDATE purchases SET state = ? WHERE id = ?", purchaseState, a.PurchaseID).Error; err != nil {
			return "", err
		}
	}
	return "processed", tx.Exec("UPDATE stripe_refunds SET state = ? WHERE provider_refund_id = ?", state, e.ObjectID).Error
}

func reviewStripeEvent(event *stripeInboxEvent, reason string) (string, error) {
	event.Reason = reason
	return "needs_review", nil
}

func appendStripeLedger(tx *gorm.DB, a stripeAttempt, kind, ref string, amount int64) error {
	return tx.Exec(`
        INSERT INTO ledger_entries (id,purchase_id,source,source_ref,entry_type,amount_minor,currency,effective_at)
        VALUES (?,?,'stripe',?,?,?,?,clock_timestamp())
    `, uuid.NewString(), a.PurchaseID, ref, kind, amount, a.Currency).Error
}

func consumeLocalInventory(tx *gorm.DB, purchase string, lines, allocation []QuoteLine) error {
	var held int64
	read := tx.Raw("SELECT quantity FROM inventory_reservations WHERE purchase_id=? AND status='held' FOR UPDATE", purchase).Scan(&held)
	if read.Error != nil {
		return read.Error
	}
	if held <= 0 {
		return fmt.Errorf("authorized capture has no inventory hold")
	}
	granted := make(map[string]int64, len(allocation))
	var count int64
	for _, line := range allocation {
		granted[line.ItemID] = line.Quantity
		count += line.Quantity
	}
	for _, line := range lines {
		if err := tx.Exec(`
            UPDATE sandbox_inventory s SET available=s.available+?
            FROM approved_quotes q WHERE q.purchase_id=? AND s.merchant_id=q.merchant_id AND s.item_id=?
        `, line.Quantity-granted[line.ItemID], purchase, line.ItemID).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec("UPDATE inventory_reservations SET status='consumed',quantity=? WHERE purchase_id=?", count, purchase).Error; err != nil {
		return err
	}
	if err := tx.Exec("INSERT INTO local_entitlements(purchase_id,quantity,granted_at) VALUES (?,?,clock_timestamp())", purchase, count).Error; err != nil {
		return err
	}
	for _, line := range allocation {
		if err := tx.Exec("INSERT INTO local_entitlement_items(purchase_id,item_id,quantity) VALUES (?,?,?)",
			purchase, line.ItemID, line.Quantity).Error; err != nil {
			return err
		}
	}
	return nil
}

func reverseRefundedUnits(tx *gorm.DB, purchase string, total int64) error {
	return rewriteRefundedUnits(tx, purchase, total, false)
}

func rewriteRefundedUnits(tx *gorm.DB, purchase string, total int64, restore bool) error {
	// Allocate accumulated refunds in reverse capture order.
	var lines []QuoteLine
	if err := tx.Raw(`
         SELECT e.item_id,e.quantity,q.unit_price_minor FROM local_entitlement_items e
         JOIN approved_quote_lines q USING(purchase_id,item_id)
         WHERE e.purchase_id=? ORDER BY e.item_id COLLATE "C" DESC
    `, purchase).Scan(&lines).Error; err != nil {
		return err
	}
	for _, line := range lines {
		units := min(line.Quantity, total/line.UnitPriceMinor)
		if err := tx.Exec(`UPDATE local_entitlement_items SET reversed_quantity=CASE WHEN ? THEN ? ELSE GREATEST(reversed_quantity,?) END
			WHERE purchase_id=? AND item_id=?`, restore, units, units, purchase, line.ItemID).Error; err != nil {
			return err
		}
		total -= units * line.UnitPriceMinor
		if units < line.Quantity {
			if !restore {
				break
			}
			total = 0
		}
	}
	return tx.Exec(`
        UPDATE local_entitlements e SET reversed_quantity=rollup.reversed,
          reversed_at=CASE WHEN rollup.reversed=e.quantity THEN COALESCE(e.reversed_at,clock_timestamp()) WHEN ? THEN NULL ELSE e.reversed_at END
        FROM (SELECT COALESCE(sum(reversed_quantity),0) AS reversed FROM local_entitlement_items WHERE purchase_id=?) rollup
        WHERE e.purchase_id=?
    `, restore, purchase, purchase).Error
}
