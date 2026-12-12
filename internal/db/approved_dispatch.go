package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

type authorizedDispatchProvider interface {
	quoteProvider
	ConfirmTestVisa(context.Context, string, string) (provider.PaymentSnapshot, error)
	CaptureTestPayment(context.Context, string, string, int64) (provider.PaymentSnapshot, error)
}

// ErrApprovalRevoked distinguishes an explicitly revoked approval from an
// expired or mismatched quote while preserving ErrQuoteMismatch compatibility.
var ErrApprovalRevoked = fmt.Errorf("%w: approval has been revoked", ErrQuoteMismatch)

// DispatchApprovedPayment serializes against intent revocation and lifecycle
// transitions. A timed-out provider call preserves its dispatch record and key.
func (d *DB) DispatchApprovedPayment(ctx context.Context, api authorizedDispatchProvider, purchaseID, operation string, amount int64) (provider.PaymentSnapshot, error) {
	return d.dispatchApprovedPayment(ctx, api, purchaseID, operation, amount, nil, nil)
}

// Test seams preserve the production lock, journal and provider paths.
func (d *DB) dispatchApprovedPayment(ctx context.Context, api authorizedDispatchProvider, purchaseID, operation string, amount int64,
	clock func(dispatchExpiryWindow) time.Time, boundary func(string)) (provider.PaymentSnapshot, error) {
	var result provider.PaymentSnapshot
	if _, err := uuid.Parse(purchaseID); err != nil || (operation != "confirm" && operation != "capture") ||
		(operation == "confirm" && amount != 0) || (operation == "capture" && amount <= 0) {
		return result, ErrQuoteMismatch
	}
	authority, scoped := ctx.Value(payProofAuthorityKey{}).(payProofAuthority)
	checkAuthority := func(tx *gorm.DB, lock bool) error {
		if scoped {
			return requirePayProofCheckout(tx, purchaseID, authority, lock)
		}
		return rejectPayProofCheckout(tx, purchaseID)
	}
	if err := checkAuthority(d.WithContext(ctx), false); err != nil {
		return result, err
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil {
		return result, err
	}
	var outcome error
	settled := false
	for _, prepare := range []bool{true, false} {
		err = d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if boundary != nil {
				boundary("before_lock")
			}
			if scoped {
				if err := checkAuthority(tx, true); err != nil {
					return err
				}
			}
			var row struct {
				ApprovedQuote
				PaymentID, StoredFingerprint string
				ApprovalID, IntentStatus     string
				SandboxCardFixture           string
				Mutable                      bool
			}
			match := tx.Raw(`
            SELECT q.*,claim.intent_id AS approval_id,i.status AS intent_status,a.provider_payment_id AS payment_id,r.request_fingerprint AS stored_fingerprint,
              EXISTS(SELECT 1 FROM managed_sandbox_debit_modes b WHERE b.purchase_id=q.purchase_id) AS sandbox_bank_debit,
              COALESCE((SELECT f.fixture FROM managed_sandbox_card_fixtures f WHERE f.purchase_id=q.purchase_id),'') AS sandbox_card_fixture,
              (p.state IN ('pending','processing') AND a.state IN ('pending','processing')) AS mutable
            FROM approved_quotes q JOIN purchases p ON p.id=q.purchase_id JOIN intents i ON i.id=p.intent_id
            JOIN quote_approval_claims claim ON claim.purchase_id=p.id AND claim.intent_id=i.id
            JOIN payment_attempts a ON a.purchase_id=p.id AND a.provider='stripe' AND a.idempotency_key=q.request_key
            JOIN payment_requests r ON r.request_key=q.request_key AND r.provider_payment_id=a.provider_payment_id
            WHERE p.id=? AND r.creation_state='provider_confirmed' AND a.provider_payment_id<>''
              AND a.state IN ('pending','processing','succeeded')
              AND approved_cart_is_valid(p.id)
              AND cart_respects_intent_products(p.id,i.id)
              AND i.merchant_id=q.merchant_id AND i.stripe_account_id=q.stripe_account_id
              AND i.currency=q.currency AND i.max_total_minor>=q.amount_minor AND q.stripe_account_id=?
              AND a.amount_minor=q.amount_minor AND a.currency=q.currency
            FOR UPDATE OF p,i,a
        `, purchaseID, account).Scan(&row)
			if match.Error != nil {
				return match.Error
			}
			if match.RowsAffected != 1 {
				return ErrQuoteMismatch
			}
			if strings.HasPrefix(row.RequestKey, payProofCheckoutKeyPrefix) != scoped ||
				(scoped && operation == "capture" && amount != row.AmountMinor) {
				return ErrPayProofGrant
			}
			captureMethod := "manual"
			card, canFixtureCard := api.(interface {
				ConfirmSandboxFixtureCard(context.Context, string, string, string) (provider.PaymentSnapshot, error)
			})
			cardMethod := "pm_card_visa"
			if row.SandboxCardFixture != "" && operation == "confirm" {
				cardMethod = stripe.SandboxCardPaymentMethod(row.SandboxCardFixture)
				if !canFixtureCard || cardMethod == "" {
					return ErrQuoteMismatch
				}
			}
			debit, canDebit := api.(interface {
				ConfirmSandboxBankDebit(context.Context, string, string, string) (provider.PaymentSnapshot, error)
			})
			if row.SandboxBankDebit {
				if operation != "confirm" || !canDebit {
					return ErrQuoteMismatch
				}
				captureMethod = "automatic"
			}
			var revoked bool
			if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM managed_revocation_evidence WHERE intent_id=?)
				OR EXISTS(SELECT 1 FROM approvals WHERE intent_id=? AND (revoked_at IS NOT NULL OR status='REVOKED'))`,
				row.ApprovalID, row.ApprovalID).Scan(&revoked).Error; err != nil {
				return err
			}
			if revoked || row.IntentStatus == "REVOKED" {
				return ErrApprovalRevoked
			}
			if row.IntentStatus != "APPROVED" {
				return ErrQuoteMismatch
			}
			var lockedGrant string
			if err := tx.Raw(`SELECT g.id FROM reusable_grant_allocations a
				JOIN reusable_payment_grants g ON g.id=a.grant_id WHERE a.purchase_id=? FOR SHARE OF g`, purchaseID).Scan(&lockedGrant).Error; err != nil {
				return err
			}
			fingerprint, err := paymentRequestFingerprint(approvedCreateRequest(row.ApprovedQuote))
			if err != nil {
				return err
			}
			if fingerprint != row.StoredFingerprint {
				return ErrQuoteMismatch
			}
			if operation == "confirm" {
				amount = row.AmountMinor
			} else if amount > row.AmountMinor {
				return ErrQuoteMismatch
			}
			lines, err := loadQuoteLines(tx, purchaseID)
			if err != nil {
				return err
			}
			if operation == "capture" {
				if _, err := allocateApprovedCapture(lines, amount, row.AmountMinor, row.TaxMinor+row.ShippingMinor+row.FeesMinor); err != nil {
					return err
				}
			}
			row.ApprovedQuote.Lines = lines
			payment, err := api.RetrievePayment(ctx, row.PaymentID)
			if err != nil {
				return err
			}
			if payment.ProviderID != row.PaymentID || payment.AmountMinor != row.AmountMinor || payment.Currency != row.Currency || payment.CaptureMethod != captureMethod {
				return ErrQuoteMismatch
			}
			var prior struct {
				AmountMinor int64
				Replayable  bool
				MayHaveSent bool
			}
			lookup := tx.Raw(`
            SELECT d.amount_minor,d.dispatched_at > clock_timestamp()-interval '23 hours' AS replayable,
              (e.evidence_basis='historical_quote' OR EXISTS (SELECT 1 FROM payment_dispatch_expiry_journal j
                WHERE j.request_key=d.request_key AND j.purchase_id=d.purchase_id AND j.payment_id=d.payment_id
                AND j.phase='transport_gate')) AS may_have_sent
            FROM approved_payment_dispatches d JOIN approved_payment_expiry e ON e.purchase_id=d.purchase_id
            WHERE d.purchase_id=? AND d.operation=? AND d.payment_id=? AND d.quote_fingerprint=?
        `, purchaseID, operation, row.PaymentID, row.RequestFingerprint).Scan(&prior)
			if lookup.Error != nil {
				return lookup.Error
			}
			if lookup.RowsAffected == 1 && prior.AmountMinor != amount {
				return ErrQuoteMismatch
			}
			if lookup.RowsAffected == 1 && (payment.Status == "succeeded" || (operation == "confirm" && payment.Status == "requires_capture") ||
				(row.SandboxBankDebit && payment.Status == "processing")) {
				if !prior.MayHaveSent {
					return ErrPaymentOutcomeUnknown
				}
				if payment.CapturedMinor > row.AmountMinor {
					return ErrPaymentOutcomeUnknown
				}
				if operation == "capture" && payment.CapturedMinor != amount {
					return ErrPaymentOutcomeUnknown
				}
				if row.SandboxBankDebit && (payment.Status != "processing" || payment.CapturedMinor != 0) {
					return ErrPaymentOutcomeUnknown
				}
				result = payment
				settled = true
				return nil
			}
			if lookup.RowsAffected == 1 && !prior.Replayable {
				return ErrPaymentOutcomeUnknown
			}
			if (row.SandboxBankDebit || (operation == "confirm" && row.SandboxCardFixture != "")) && prior.MayHaveSent {
				return ErrPaymentOutcomeUnknown
			}
			if !row.Mutable {
				return ErrQuoteMismatch
			}
			if _, _, err := readDispatchWindowAt(tx, purchaseID, clock); err != nil {
				return err
			}
			if operation == "confirm" && payment.Status != "requires_payment_method" && payment.Status != "requires_confirmation" {
				return ErrPaymentOutcomeUnknown
			}
			if operation == "capture" {
				if payment.Status != "requires_capture" {
					return ErrPaymentOutcomeUnknown
				}
				var authorized int64
				if err := tx.Raw(`SELECT count(*) FROM approved_payment_dispatches c WHERE c.purchase_id=? AND c.operation='confirm'
					AND (NOT ? OR EXISTS (SELECT 1 FROM payment_dispatch_expiry_journal j WHERE j.purchase_id=c.purchase_id
						AND j.operation=c.operation AND j.payment_id=c.payment_id AND j.request_key=c.request_key AND j.phase='transport_gate'))`, purchaseID, scoped).Scan(&authorized).Error; err != nil {
					return err
				}
				if authorized != 1 {
					return ErrQuoteMismatch
				}
			}
			var approvals []struct {
				ID      string
				Revoked bool
			}
			if err := tx.Raw(`
            SELECT a.id,(a.revoked_at IS NOT NULL OR a.status='REVOKED') AS revoked
            FROM approvals a JOIN purchases p ON p.intent_id=a.intent_id
            WHERE p.id=? ORDER BY a.id FOR UPDATE OF a
        `, purchaseID).Scan(&approvals).Error; err != nil {
				return err
			}
			for _, approval := range approvals {
				if approval.Revoked {
					return ErrApprovalRevoked
				}
			}
			if err := holdLocalInventory(tx, row.ApprovedQuote); err != nil {
				return err
			}
			key := fmt.Sprintf("intentguard-%s-%s", operation, purchaseID)
			if err := tx.Exec(`
            INSERT INTO approved_payment_dispatches (purchase_id,operation,payment_id,quote_fingerprint,request_key,amount_minor)
            VALUES (?,?,?,?,?,?) ON CONFLICT (purchase_id,operation) DO NOTHING
        `, purchaseID, operation, row.PaymentID, row.RequestFingerprint, key, amount).Error; err != nil {
				return err
			}
			if prepare {
				if err := tx.Exec("SET LOCAL synchronous_commit=on").Error; err != nil {
					return err
				}
				if boundary != nil {
					boundary("before_dispatch_prepare_commit")
				}
				return nil
			}
			window, deadline, err := readDispatchWindowAt(tx, purchaseID, clock)
			if err != nil {
				return err
			}
			mutationCtx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			attemptID := uuid.NewString()
			amountSource := "sealed_quote"
			wireDigest := ""
			fields := url.Values{"payment_method": {cardMethod}, "return_url": {"http://127.0.0.1:8090/"}}
			if row.SandboxBankDebit {
				fields = stripe.SandboxBankDebitConfirmation(row.Currency)
			}
			var captureAuthorization *provider.CaptureAuthorization
			if operation == "capture" {
				amountSource = "dispatch_amount_validated_against_sealed_cart"
				fields = url.Values{"amount_to_capture": {strconv.FormatInt(amount, 10)}}
				mutationCtx = provider.WithCaptureAuthorizationObserver(mutationCtx, func(a provider.CaptureAuthorization) {
					captureAuthorization = &a
				})
			}
			mutationCtx = provider.WithMutationRequestGate(mutationCtx, func(actual provider.MutationRequest) error {
				digest, err := checkStripeMutation(actual, stripePaymentIntentURL+"/"+row.PaymentID+"/"+operation, key, fields)
				if err == nil {
					wireDigest = fmt.Sprintf("%x", digest)
				}
				return err
			})
			journal := func(journalCtx context.Context, phase string) error {
				var provenance *string
				if phase == "transport_gate" {
					raw, err := json.Marshal(map[string]any{
						"operation": operation, "amount_minor": amount, "currency": row.Currency,
						"payment_id": row.PaymentID, "account": account, "key_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(key))),
						"approval_id": row.ApprovalID, "purchase_id": purchaseID, "revoked": revoked,
						"wire_request_sha256":   wireDigest,
						"capture_authorization": captureAuthorization,
						"field_sources": map[string]string{"operation": "managed_dispatch", "amount_minor": amountSource,
							"currency": "sealed_quote_and_provider_snapshot", "payment_id": "durable_attempt_and_provider_snapshot",
							"account": "authenticated_provider_and_registry", "key_sha256": "stable_dispatch_key",
							"approval_id": "immutable_claim", "purchase_id": "immutable_claim", "revoked": "locked_authorization"},
					})
					if err != nil {
						return err
					}
					value := string(raw)
					provenance = &value
				}
				return d.recordDispatchExpiry(journalCtx, attemptID, phase, purchaseID, operation, row.PaymentID, account, key, window, provenance)
			}
			if err := journal(mutationCtx, "authorized"); err != nil {
				return err
			}
			if provider.CheckMutationGate(mutationCtx) != nil {
				return ErrQuoteMismatch
			}
			mutationCtx = provider.WithMutationGate(mutationCtx, func() error {
				if scoped {
					if err := checkAuthority(tx, false); err != nil {
						return err
					}
				}
				if err := journal(mutationCtx, "transport_gate"); err != nil {
					return err
				}
				if boundary != nil {
					boundary("after_transport_journal")
				}
				// Recheck the PostgreSQL clock after the independent journal round trip.
				_, _, err := readDispatchWindowAt(tx, purchaseID, clock)
				return err
			})
			var wrote sync.Once
			mutationCtx = provider.WithMutationWriteObserver(mutationCtx, func() {
				wrote.Do(func() {
					writeCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
					defer done()
					// The provider outcome is still journaled if this observation cannot be saved.
					_ = journal(writeCtx, "request_written")
				})
			})
			confirmState := "requires_capture"
			if row.SandboxBankDebit {
				confirmState = "processing"
				result, outcome = debit.ConfirmSandboxBankDebit(mutationCtx, row.PaymentID, key, row.Currency)
			} else if operation == "confirm" && row.SandboxCardFixture != "" {
				result, outcome = card.ConfirmSandboxFixtureCard(mutationCtx, row.PaymentID, key, row.SandboxCardFixture)
			} else if operation == "confirm" {
				result, outcome = api.ConfirmTestVisa(mutationCtx, row.PaymentID, key)
			} else {
				result, outcome = api.CaptureTestPayment(mutationCtx, row.PaymentID, key, amount)
			}
			if outcome != nil {
				if !errors.Is(outcome, ErrQuoteMismatch) {
					outcome = ErrPaymentOutcomeUnknown
				}
			}
			if outcome == nil && (result.ProviderID != row.PaymentID || result.Currency != row.Currency || result.AmountMinor != row.AmountMinor ||
				(operation == "confirm" && (result.Status != confirmState || result.CapturedMinor != 0)) ||
				(operation == "capture" && (result.Status != "succeeded" || result.CapturedMinor != amount))) {
				outcome = ErrPaymentOutcomeUnknown
			}
			phase := "provider_confirmed"
			if outcome != nil {
				phase = "outcome_uncertain"
			}
			if errors.Is(outcome, ErrQuoteMismatch) {
				phase = "blocked"
			}
			auditCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer done()
			if err := journal(auditCtx, phase); err != nil {
				outcome = ErrPaymentOutcomeUnknown
			}
			return nil
		})
		if err != nil {
			return provider.PaymentSnapshot{}, err
		}
		if outcome != nil {
			return provider.PaymentSnapshot{}, outcome
		}
		if settled {
			break
		}
		if prepare && boundary != nil {
			boundary("after_prepare")
		}
	}
	return result, nil
}

type dispatchExpiryWindow struct{ IssuedAt, DeadlineAt, DecisionAt time.Time }

func readDispatchWindowAt(tx *gorm.DB, purchase string, clock func(dispatchExpiryWindow) time.Time) (dispatchExpiryWindow, time.Time, error) {
	var window dispatchExpiryWindow
	// Anchor before the database round trip. All elapsed client-side time
	// reduces the window, regardless of the two machines' wall-clock skew.
	anchor := time.Now()
	r := tx.Raw(`SELECT e.issued_at,LEAST(e.deadline_at,i.expires_at,q.expires_at,g.expires_at) AS deadline_at,
		clock_timestamp() AS decision_at
		FROM approved_payment_expiry e JOIN approved_quotes q ON q.purchase_id=e.purchase_id
		JOIN purchases p ON p.id=e.purchase_id JOIN intents i ON i.id=p.intent_id
		LEFT JOIN reusable_grant_allocations a ON a.purchase_id=p.id LEFT JOIN reusable_payment_grants g ON g.id=a.grant_id
		WHERE p.id=?`, purchase).Scan(&window)
	if r.Error != nil {
		return window, time.Time{}, r.Error
	}
	if clock != nil {
		window.DecisionAt = clock(window)
	}
	deadline, active := dispatchWindowDeadline(window, anchor, time.Now())
	if r.RowsAffected != 1 {
		return window, deadline, fmt.Errorf("%w: approval expired or expiry evidence unavailable", ErrQuoteMismatch)
	}
	if !active {
		return window, deadline, fmt.Errorf("%w: approval window inactive (issued %s, decision %s, deadline %s)",
			ErrQuoteMismatch, window.IssuedAt.UTC().Format(time.RFC3339Nano), window.DecisionAt.UTC().Format(time.RFC3339Nano),
			window.DeadlineAt.UTC().Format(time.RFC3339Nano))
	}
	return window, deadline, nil
}

func dispatchWindowDeadline(window dispatchExpiryWindow, anchor, observed time.Time) (time.Time, bool) {
	deadline := anchor.Add(window.DeadlineAt.Sub(window.DecisionAt))
	return deadline, !window.IssuedAt.IsZero() && !window.DeadlineAt.IsZero() && !window.DecisionAt.Before(window.IssuedAt) &&
		window.DecisionAt.Before(window.DeadlineAt) && observed.Before(deadline)
}

func (d *DB) recordDispatchExpiry(ctx context.Context, attempt, phase, purchase, operation, payment, account, key string, window dispatchExpiryWindow, provenance *string) error {
	return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL synchronous_commit=on").Error; err != nil {
			return err
		}
		if phase == "transport_gate" {
			// This transaction is independent of the dispatch transaction. It can
			// authorize transmission only from committed checkout and dispatch rows.
			var bound bool
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM approved_quotes q
				JOIN payment_requests r ON r.request_key=q.request_key AND r.creation_state='provider_confirmed'
				JOIN payment_attempts a ON a.purchase_id=q.purchase_id AND a.provider='stripe' AND a.idempotency_key=q.request_key
				  AND a.provider_payment_id=r.provider_payment_id AND a.amount_minor=q.amount_minor AND a.currency=q.currency
				JOIN approved_payment_dispatches d ON d.purchase_id=q.purchase_id AND d.payment_id=a.provider_payment_id
				  AND d.quote_fingerprint=q.request_fingerprint
				WHERE q.purchase_id=? AND q.stripe_account_id=? AND d.payment_id=? AND d.payment_id<>'' AND d.operation=? AND d.request_key=?)`,
				purchase, account, payment, operation, key).Scan(&bound).Error; err != nil {
				return err
			}
			if !bound {
				return ErrQuoteMismatch
			}
		}
		r := tx.Exec(`INSERT INTO payment_dispatch_expiry_journal
		(attempt_id,phase,purchase_id,operation,payment_id,stripe_account_id,request_key,approval_issued_at,deadline_at,decision_at,transport_provenance)
		SELECT ?,?,?,?,?,?,?,?,?,?,CAST(? AS jsonb) WHERE (NOT ? OR clock_timestamp()<CAST(? AS timestamptz))`,
			attempt, phase, purchase, operation, payment, account, key, window.IssuedAt, window.DeadlineAt, window.DecisionAt,
			provenance, phase == "authorized" || phase == "transport_gate", window.DeadlineAt)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return fmt.Errorf("%w: approval expired at transport boundary", ErrQuoteMismatch)
		}
		return nil
	})
}

func holdLocalInventory(tx *gorm.DB, q ApprovedQuote) error {
	var status string
	if err := tx.Raw("SELECT status FROM inventory_reservations WHERE purchase_id=?", q.PurchaseID).Scan(&status).Error; err != nil {
		return err
	}
	if status == "held" {
		return nil
	}
	if status == "consumed" {
		return ErrQuoteMismatch
	}
	for _, line := range q.Lines {
		updated := tx.Exec("UPDATE sandbox_inventory SET available=available-? WHERE merchant_id=? AND item_id=? AND available>=?",
			line.Quantity, q.MerchantID, line.ItemID, line.Quantity)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return fmt.Errorf("approved inventory is unavailable")
		}
	}
	return tx.Exec(`
        INSERT INTO inventory_reservations (purchase_id,quantity,status,expires_at) VALUES (?,?,'held',?)
        ON CONFLICT (purchase_id) DO UPDATE SET status='held'
    `, q.PurchaseID, q.Quantity, q.ExpiresAt).Error
}

func releaseLocalInventory(tx *gorm.DB, purchase string) error {
	return tx.Exec(`
        WITH released AS (
            UPDATE inventory_reservations SET status='released'
            WHERE purchase_id=? AND status='held' RETURNING purchase_id,quantity
        )
        UPDATE sandbox_inventory s SET available=s.available+line.quantity
        FROM released r JOIN approved_quotes q ON q.purchase_id=r.purchase_id
        JOIN approved_quote_lines line ON line.purchase_id=q.purchase_id
        WHERE s.merchant_id=q.merchant_id AND s.item_id=line.item_id
    `, purchase).Error
}

// SetInitialInventory publishes stock for a registered merchant item. The
// operator cannot use it to reset live counts or overwrite reservations.
func (d *DB) SetInitialInventory(ctx context.Context, merchant, item string, available int64) error {
	if merchant == "" || item == "" || available < 0 {
		return fmt.Errorf("invalid initial inventory")
	}
	result := d.WithContext(ctx).Exec(`
        INSERT INTO sandbox_inventory(merchant_id,item_id,available)
        SELECT ?,?,? WHERE EXISTS (SELECT 1 FROM pg_class WHERE oid='sandbox_inventory'::regclass
            AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user))
    `, merchant, item, available)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrTrustedOperatorRequired
	}
	return nil
}

// ReleaseExpiredApprovedInventory releases stock only after the authenticated
// provider reports that the original payment is canceled. An uncertain
// provider outcome leaves the reservation untouched.
func (d *DB) ReleaseExpiredApprovedInventory(ctx context.Context, api quoteProvider, purchase string) error {
	if _, err := uuid.Parse(purchase); err != nil {
		return ErrQuoteMismatch
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil {
		return err
	}
	return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var binding struct {
			AttemptID, PaymentID, Currency string
			AmountMinor                    int64
		}
		matched := tx.Raw(`
            SELECT a.id AS attempt_id,a.provider_payment_id AS payment_id,q.currency,q.amount_minor
            FROM approved_quotes q JOIN purchases p ON p.id=q.purchase_id
            JOIN intents i ON i.id=p.intent_id
            JOIN payment_attempts a ON a.purchase_id=p.id AND a.provider='stripe' AND a.idempotency_key=q.request_key
            JOIN payment_requests request ON request.request_key=q.request_key AND request.provider_payment_id=a.provider_payment_id
            JOIN inventory_reservations r ON r.purchase_id=p.id
            WHERE p.id=? AND p.state IN ('pending','processing','payment_failed')
              AND a.state IN ('pending','processing','payment_failed') AND r.status='held'
              AND LEAST(q.expires_at,i.expires_at,r.expires_at)<=clock_timestamp()
              AND q.stripe_account_id=? AND i.stripe_account_id=q.stripe_account_id
              AND i.merchant_id=q.merchant_id AND a.amount_minor=q.amount_minor AND a.currency=q.currency
            FOR UPDATE OF p,i,a,r
        `, purchase, account).Scan(&binding)
		if matched.Error != nil {
			return matched.Error
		}
		if matched.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		evidence, err := api.RetrievePayment(ctx, binding.PaymentID)
		if err != nil || evidence.ProviderID != binding.PaymentID || evidence.Status != "canceled" ||
			evidence.AmountMinor != binding.AmountMinor || evidence.Currency != binding.Currency ||
			evidence.CaptureMethod != "manual" || evidence.CapturedMinor != 0 {
			return ErrPaymentOutcomeUnknown
		}
		if err := tx.Exec(`INSERT INTO inventory_cancellation_observations
			(id,attempt_id,stripe_account_id,payment_id,currency,authorized_minor) VALUES (?,?,?,?,?,?)`,
			uuid.NewString(), binding.AttemptID, account, binding.PaymentID, binding.Currency, binding.AmountMinor).Error; err != nil {
			return err
		}
		if err := releaseLocalInventory(tx, purchase); err != nil {
			return err
		}
		if err := enqueueCompensation(tx, purchase); err != nil {
			return err
		}
		if err := tx.Exec("UPDATE payment_attempts SET state='canceled' WHERE id=?", binding.AttemptID).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE purchases SET state='canceled' WHERE id=?", purchase).Error
	})
}
