package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

var ErrTrustedOperatorRequired = errors.New("authenticated database schema owner required")
var ErrQuoteMismatch = errors.New("checkout does not match an active approved quote")

// ProvisionMerchant is an operator-only operation. PostgreSQL authenticates the
// session and the schema owner is the authority for this sandbox registry.
func (d *DB) ProvisionMerchant(ctx context.Context, merchant, account string) error {
	if merchant == "" || account == "" {
		return fmt.Errorf("merchant and Stripe account are required")
	}
	result := d.WithContext(ctx).Exec(`
        INSERT INTO trusted_merchants (merchant_id, stripe_account_id)
        SELECT ?, ? WHERE EXISTS (
            SELECT 1 FROM pg_class WHERE oid = 'trusted_merchants'::regclass AND relowner = (SELECT oid FROM pg_roles WHERE rolname = session_user)
        )
    `, merchant, account)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrTrustedOperatorRequired
	}
	return nil
}

type PayableComponents struct {
	TaxMinor      int64 `json:"tax_minor,omitempty"`
	ShippingMinor int64 `json:"shipping_minor,omitempty"`
	FeesMinor     int64 `json:"fees_minor,omitempty"`
}

type QuoteApproval struct {
	GrantID        string      `json:"grant_id,omitempty"`
	Lines          []QuoteLine `json:"lines,omitempty"`
	PurchaseID     string      `json:"purchase_id"`
	ItemID         string      `json:"item_id"`
	RequestKey     string      `json:"request_key"`
	Quantity       int64       `json:"quantity"`
	UnitPriceMinor int64       `json:"unit_price_minor"`
	ExpiresAt      time.Time   `json:"expires_at"`
	PayableComponents
}

type ApprovedQuote struct {
	Lines                                                                                     []QuoteLine `json:",omitempty" gorm:"-"`
	PurchaseID, MerchantID, StripeAccountID, ItemID, RequestKey, RequestFingerprint, Currency string
	Quantity, UnitPriceMinor, AmountMinor                                                     int64
	ApprovedAt, ExpiresAt                                                                     time.Time
	SandboxBankDebit                                                                          bool `json:",omitempty"`
	PayableComponents
}

// EnableSandboxBankDebit selects the failure-only sandbox payment rail before
// a checkout request exists. It never changes the sealed amount or identities.
func (d *DB) EnableSandboxBankDebit(ctx context.Context, purchase string) error {
	if _, err := uuid.Parse(purchase); err != nil {
		return ErrQuoteMismatch
	}
	return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSandboxFixturePurchase(tx, purchase); err != nil {
			return err
		}
		if err := rejectPayProofCheckout(tx, purchase); err != nil {
			return err
		}
		var id string
		row := tx.Raw(`SELECT p.id FROM purchases p JOIN approved_quotes q ON q.purchase_id=p.id
			JOIN intents i ON i.id=p.intent_id WHERE p.id=? AND q.currency IN ('usd','eur') AND q.amount_minor<=1500 AND p.state='pending'
			AND i.status='APPROVED' AND LEAST(i.expires_at,q.expires_at)>clock_timestamp()
			AND NOT EXISTS(SELECT 1 FROM payment_requests r WHERE r.request_key=q.request_key)
			AND NOT EXISTS(SELECT 1 FROM managed_checkout_provenance m WHERE m.purchase_id=p.id)
			AND NOT EXISTS(SELECT 1 FROM managed_sandbox_card_fixtures f WHERE f.purchase_id=p.id)
			AND EXISTS(SELECT 1 FROM pg_class WHERE oid='managed_sandbox_debit_modes'::regclass
				AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user)) FOR UPDATE OF p`, purchase).Scan(&id)
		if row.Error != nil {
			return row.Error
		}
		if row.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		return tx.Exec("INSERT INTO managed_sandbox_debit_modes(purchase_id) VALUES (?) ON CONFLICT DO NOTHING", purchase).Error
	})
}

// SelectSandboxCardFixture chooses a fixed Stripe testing method before create.
func (d *DB) SelectSandboxCardFixture(ctx context.Context, purchase, fixture string) error {
	if _, err := uuid.Parse(purchase); err != nil {
		return ErrQuoteMismatch
	}
	return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSandboxFixturePurchase(tx, purchase); err != nil {
			return err
		}
		// An owner may choose the Stripe available-balance card for a scoped
		// sandbox purchase before create. The grant still gates every send.
		if fixture != "available_balance" {
			if err := rejectPayProofCheckout(tx, purchase); err != nil {
				return err
			}
		}
		var id string
		row := tx.Raw(`SELECT p.id FROM purchases p JOIN approved_quotes q ON q.purchase_id=p.id
			JOIN intents i ON i.id=p.intent_id WHERE p.id=? AND q.currency='usd' AND q.amount_minor<=1500 AND p.state='pending'
			AND i.status='APPROVED' AND LEAST(i.expires_at,q.expires_at)>clock_timestamp()
			AND NOT EXISTS(SELECT 1 FROM payment_requests r WHERE r.request_key=q.request_key)
			AND NOT EXISTS(SELECT 1 FROM managed_checkout_provenance m WHERE m.purchase_id=p.id)
			AND NOT EXISTS(SELECT 1 FROM managed_sandbox_debit_modes b WHERE b.purchase_id=p.id)
			AND EXISTS(SELECT 1 FROM pg_class WHERE oid='managed_sandbox_card_fixtures'::regclass
				AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user)) FOR UPDATE OF p`, purchase).Scan(&id)
		if row.Error != nil {
			return row.Error
		}
		if row.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		return tx.Exec("INSERT INTO managed_sandbox_card_fixtures(purchase_id,fixture) VALUES (?,?)", purchase, fixture).Error
	})
}

func lockSandboxFixturePurchase(tx *gorm.DB, purchase string) error {
	var id string
	l := tx.Raw("SELECT id::text FROM purchases WHERE id=? FOR UPDATE", purchase).Scan(&id)
	if l.Error != nil {
		return l.Error
	}
	if l.RowsAffected != 1 {
		return ErrQuoteMismatch
	}
	return nil
}

// ApproveQuote derives merchant, account and currency from the stored intent and
// trusted registry. A previously bound intent cannot be switched to another account.
func (d *DB) ApproveQuote(ctx context.Context, input QuoteApproval) (ApprovedQuote, error) {
	return d.approveQuote(ctx, input, nil)
}

func (d *DB) approveQuote(ctx context.Context, input QuoteApproval, boundary func(string) error) (ApprovedQuote, error) {

	var q ApprovedQuote
	if _, err := uuid.Parse(input.PurchaseID); err != nil || input.RequestKey == "" || len(input.RequestKey) > 255 {
		return q, ErrQuoteMismatch
	}
	lines, total, quantity, err := canonicalQuoteLines(input)
	if err != nil {
		return q, err
	}

	rejectedReplay := false
	err = d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row struct {
			IntentID, MerchantID, StripeAccountID, Currency string
			Allowed                                         bool
		}
		r := tx.Raw(`
            SELECT i.id AS intent_id, i.merchant_id, m.stripe_account_id, i.currency,
                (i.status = 'APPROVED' AND p.state = 'pending' AND i.max_total_minor >= ?
                 AND CAST(? AS timestamptz) <= i.expires_at AND CAST(? AS timestamptz) > clock_timestamp()
                 AND (i.stripe_account_id IS NULL OR i.stripe_account_id = m.stripe_account_id)) AS allowed
            FROM purchases p JOIN intents i ON p.intent_id = i.id
            JOIN trusted_merchants m ON m.merchant_id = i.merchant_id
            WHERE p.id = ? AND EXISTS (
                SELECT 1 FROM pg_class WHERE oid = 'approved_quotes'::regclass
                  AND relowner = (SELECT oid FROM pg_roles WHERE rolname = session_user)
            ) FOR UPDATE OF p,i
        `, total, input.ExpiresAt, input.ExpiresAt, input.PurchaseID).Scan(&row)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		// Serialize reuse of a checkout key even when callers lock different intents.
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", input.RequestKey).Error; err != nil {
			return err
		}
		replay := tx.Exec(`INSERT INTO managed_approval_replay_evidence
			(approval_id,winning_purchase_id,rejected_purchase_id,rejected_key_hash)
			SELECT c.intent_id,c.purchase_id,?,sha256(convert_to(?,'UTF8'))
			FROM quote_approval_claims c JOIN approved_quotes q USING(purchase_id)
			WHERE c.intent_id=? OR q.request_key=? ORDER BY (c.intent_id=?) DESC LIMIT 1`,
			input.PurchaseID, input.RequestKey, row.IntentID, input.RequestKey, row.IntentID)
		if replay.Error != nil {
			return replay.Error
		}
		if replay.RowsAffected != 0 {
			rejectedReplay = true
			return nil
		}
		if !row.Allowed {
			return ErrQuoteMismatch
		}
		for _, line := range lines {
			var allowed bool
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM intent_product_limits WHERE intent_id=? AND item_id=? AND max_quantity>=?)`,
				row.IntentID, line.ItemID, line.Quantity).Scan(&allowed).Error; err != nil {
				return err
			}
			if !allowed {
				return ErrQuoteMismatch
			}
		}
		q = ApprovedQuote{PurchaseID: input.PurchaseID, MerchantID: row.MerchantID, StripeAccountID: row.StripeAccountID,
			ItemID: lines[0].ItemID, RequestKey: input.RequestKey, Currency: row.Currency, Quantity: quantity,
			UnitPriceMinor: lines[0].UnitPriceMinor, AmountMinor: total, ExpiresAt: input.ExpiresAt.UTC(), Lines: lines,
			PayableComponents: input.PayableComponents}
		raw, err := json.Marshal(q)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(raw)
		q.RequestFingerprint = hex.EncodeToString(digest[:])
		if err := tx.Exec("UPDATE intents SET stripe_account_id = ? WHERE id = ?", q.StripeAccountID, row.IntentID).Error; err != nil {
			return err
		}
		insert := tx.Raw(`
            INSERT INTO approved_quotes (purchase_id,merchant_id,stripe_account_id,item_id,quantity,unit_price_minor,
                amount_minor,currency,expires_at,request_key,request_fingerprint,tax_minor,shipping_minor,fees_minor)
            VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING approved_at
        `, q.PurchaseID, q.MerchantID, q.StripeAccountID, q.ItemID, q.Quantity, q.UnitPriceMinor, q.AmountMinor, q.Currency,
			q.ExpiresAt, q.RequestKey, q.RequestFingerprint, q.TaxMinor, q.ShippingMinor, q.FeesMinor).Scan(&q.ApprovedAt)
		if insert.Error != nil {
			return insert.Error
		}
		for _, line := range lines {
			if err := tx.Exec("INSERT INTO approved_quote_lines(purchase_id,item_id,quantity,unit_price_minor) VALUES (?,?,?,?)",
				q.PurchaseID, line.ItemID, line.Quantity, line.UnitPriceMinor).Error; err != nil {
				return err
			}
		}
		claim := tx.Exec("INSERT INTO quote_approval_claims (intent_id,purchase_id) VALUES (?,?) ON CONFLICT DO NOTHING",
			row.IntentID, q.PurchaseID)
		if claim.Error != nil {
			return claim.Error
		}
		if claim.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		if input.GrantID != "" {
			if err := reserveReusableGrant(tx, input.GrantID, q); err != nil {
				return err
			}
		}
		if boundary != nil {
			return boundary("before_quote_commit")
		}
		return nil
	})
	if err != nil {
		return ApprovedQuote{}, err
	}
	if rejectedReplay {
		return ApprovedQuote{}, ErrQuoteMismatch
	}
	if boundary != nil {
		if err := boundary("after_quote_commit"); err != nil {
			return ApprovedQuote{}, err
		}
	}
	return q, nil
}

type quoteProvider interface {
	paymentRequestProvider
	AuthenticatedAccount(context.Context) (string, error)
}

// RequestApprovedPayment creates or recovers an unconfirmed payment from the
// stored quote. The key, merchant, currency, and amount come from the quote.
func (d *DB) RequestApprovedPayment(ctx context.Context, api quoteProvider, purchaseID string) (provider.PaymentSnapshot, error) {
	return d.requestApprovedPayment(ctx, api, purchaseID, nil, false, false, "")
}

// ReplayApprovedCheckout reconciles first and can resend a single previously
// gated Stripe create using its original key and exact wire digest.
func (d *DB) ReplayApprovedCheckout(ctx context.Context, api quoteProvider, purchaseID string) (provider.PaymentSnapshot, error) {
	return d.requestApprovedPayment(ctx, api, purchaseID, nil, true, false, "")
}

// ReconcileApprovedCheckout binds an existing object by affirmative Stripe
// readback. It cannot start a create or consume a replay gate.
func (d *DB) ReconcileApprovedCheckout(ctx context.Context, api quoteProvider, purchaseID string) (provider.PaymentSnapshot, error) {
	return d.requestApprovedPayment(ctx, api, purchaseID, nil, false, true, "")
}

// ReconcileApprovedCheckoutFromEvent recovers without a list result by using
// a signed, durably accepted Stripe creation event and independent readback.
func (d *DB) ReconcileApprovedCheckoutFromEvent(ctx context.Context, api quoteProvider, purchaseID, eventID string) (provider.PaymentSnapshot, error) {
	if eventID == "" {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	return d.requestApprovedPayment(ctx, api, purchaseID, nil, false, true, eventID)
}

func (d *DB) requestApprovedPayment(ctx context.Context, api quoteProvider, purchaseID string, boundary func(string), replay, reconcileOnly bool, eventID string) (provider.PaymentSnapshot, error) {
	var selection struct {
		ApprovedQuote
		Active, Started, PayProofMarked bool
	}
	if _, err := uuid.Parse(purchaseID); err != nil {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	authority, hasAuthority := ctx.Value(payProofAuthorityKey{}).(payProofAuthority)
	adapter, guarded := api.(interface{ CheckoutWireGuarded() bool })
	wireGuarded := guarded && adapter.CheckoutWireGuarded()
	selected := d.WithContext(ctx).Raw(`
        SELECT q.*,EXISTS(SELECT 1 FROM managed_sandbox_debit_modes b WHERE b.purchase_id=q.purchase_id) AS sandbox_bank_debit,
		  (q.request_key LIKE ?) AS pay_proof_marked,
          (i.status='APPROVED' AND LEAST(q.expires_at,i.expires_at)>clock_timestamp()
          AND NOT EXISTS (SELECT 1 FROM managed_revocation_evidence v WHERE v.intent_id=i.id)) AS active,
          EXISTS (SELECT 1 FROM payment_requests r WHERE r.request_key=q.request_key AND r.creation_state<>'prepared') AS started
        FROM approved_quotes q JOIN purchases p ON p.id=q.purchase_id
        JOIN intents i ON i.id=p.intent_id
        JOIN quote_approval_claims claim ON claim.purchase_id=p.id AND claim.intent_id=i.id
        WHERE p.id=? AND p.state='pending'
          AND approved_cart_is_valid(p.id)
          AND cart_respects_intent_products(p.id,i.id)
          AND i.merchant_id=q.merchant_id AND i.stripe_account_id=q.stripe_account_id
          AND i.currency=q.currency AND i.max_total_minor>=q.amount_minor
    `, payProofCheckoutKeyPrefix+"%", purchaseID).Scan(&selection)
	if selected.Error != nil {
		return provider.PaymentSnapshot{}, selected.Error
	}
	if selected.RowsAffected != 1 || (!selection.Active && !selection.Started) {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	if selection.PayProofMarked && !reconcileOnly {
		if !hasAuthority || replay || !wireGuarded {
			return provider.PaymentSnapshot{}, ErrPayProofGrant
		}
		if err := requirePayProofCheckout(d.WithContext(ctx), purchaseID, authority, false); err != nil {
			return provider.PaymentSnapshot{}, err
		}
	}
	if reconcileOnly && !selection.Started {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	if replay {
		adapter, ok := api.(interface{ SupportsCheckoutReplay() bool })
		if !selection.Started || !ok || !adapter.SupportsCheckoutReplay() {
			return provider.PaymentSnapshot{}, ErrQuoteMismatch
		}
	}
	quote := selection.ApprovedQuote
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if account != quote.StripeAccountID {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	request := approvedCreateRequest(quote)
	fingerprint, err := paymentRequestFingerprint(request)
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	err = d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSandboxFixturePurchase(tx, purchaseID); err != nil {
			return err
		}
		return tx.Exec(`
		INSERT INTO managed_checkout_provenance(purchase_id,approval_id,stripe_account_id,request_fingerprint,cart_hash,field_sources)
		SELECT q.purchase_id,c.intent_id,q.stripe_account_id,?,s.cart_hash,
		       jsonb_build_object('amount','sealed_quote','currency','approved_intent','capture_method','server_policy',
		           'idempotency_key','immutable_quote','request_marker','sha256_of_immutable_quote_key',
		           'stripe_account','authenticated_provider_and_registry')
		FROM approved_quotes q JOIN quote_approval_claims c USING(purchase_id)
		JOIN approved_cart_seals s USING(purchase_id)
		WHERE q.purchase_id=? AND q.stripe_account_id=? AND approved_cart_is_valid(q.purchase_id)
		AND EXISTS (SELECT 1 FROM managed_sandbox_debit_modes b WHERE b.purchase_id=q.purchase_id)=?
		ON CONFLICT DO NOTHING`, fingerprint, purchaseID, account, quote.SandboxBankDebit).Error
	})
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	var verified bool
	if err := d.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM managed_checkout_provenance
		WHERE purchase_id=? AND stripe_account_id=? AND request_fingerprint=?)`, purchaseID, account, fingerprint).Scan(&verified).Error; err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if !verified {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	mutationCtx := provider.WithMutationRequestGate(ctx, func(actual provider.MutationRequest) error {
		fields := url.Values{
			"amount": {strconv.FormatInt(quote.AmountMinor, 10)}, "currency": {quote.Currency}, "capture_method": {"manual"},
			"metadata[intentguard_request]": {fmt.Sprintf("%x", sha256.Sum256([]byte(quote.RequestKey)))},
		}
		if quote.SandboxBankDebit {
			fields.Set("capture_method", "automatic")
			fields.Set("payment_method_types[]", stripe.SandboxBankDebitType(quote.Currency))
		}
		digest, err := checkStripeMutation(actual, stripePaymentIntentURL, quote.RequestKey, fields)
		if err != nil {
			return err
		}
		return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL synchronous_commit=on").Error; err != nil {
				return err
			}
			if selection.PayProofMarked {
				if err := requirePayProofCheckout(tx, purchaseID, authority, true); err != nil {
					return err
				}
			}
			if replay {
				gate := tx.Exec(`INSERT INTO managed_checkout_replay_gate(purchase_id,request_sha256)
					SELECT q.purchase_id,w.request_sha256 FROM approved_quotes q JOIN purchases p ON p.id=q.purchase_id
					JOIN intents i ON i.id=p.intent_id JOIN managed_checkout_wire_evidence w ON w.purchase_id=q.purchase_id
					JOIN payment_requests r ON r.request_key=q.request_key
					WHERE q.purchase_id=? AND w.request_sha256=? AND r.checkout_wire_guarded AND r.provider_payment_id IS NULL
					AND r.first_attempt_at<=w.checked_at AND w.checked_at<=clock_timestamp()
					AND r.first_attempt_at>clock_timestamp()-interval '23 hours'
					AND p.state='pending' AND i.status='APPROVED' AND LEAST(q.expires_at,i.expires_at)>clock_timestamp()
					AND NOT EXISTS (SELECT 1 FROM managed_revocation_evidence v WHERE v.intent_id=i.id)
					AND NOT EXISTS (SELECT 1 FROM approvals a WHERE a.intent_id=i.id AND (a.status='REVOKED' OR a.revoked_at IS NOT NULL))
					ON CONFLICT DO NOTHING`, purchaseID, digest[:])
				if gate.Error != nil {
					return gate.Error
				}
				if gate.RowsAffected != 1 {
					return ErrQuoteMismatch
				}
				return nil
			}
			written := tx.Exec(`INSERT INTO managed_checkout_wire_evidence(purchase_id,request_sha256)
				SELECT q.purchase_id,? FROM approved_quotes q JOIN purchases p ON p.id=q.purchase_id JOIN intents i ON i.id=p.intent_id
				WHERE q.purchase_id=? AND p.state='pending' AND i.status='APPROVED' AND LEAST(q.expires_at,i.expires_at)>clock_timestamp()
				AND NOT EXISTS (SELECT 1 FROM managed_revocation_evidence v WHERE v.intent_id=i.id)`, digest[:], purchaseID)
			if written.Error != nil {
				return written.Error
			}
			if written.RowsAffected != 1 {
				return ErrQuoteMismatch
			}
			return nil
		})
	})
	payment, err := d.requestPaymentWithWirePolicy(mutationCtx, api, request, boundary, wireGuarded, selection.Active && !replay && !reconcileOnly, selection.Active && replay, reconcileOnly, checkoutEventHint{eventID: eventID, accountID: account})
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if boundary != nil {
		boundary("after_provider_binding_before_attempt")
	}
	err = d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL synchronous_commit=on").Error; err != nil {
			return err
		}
		if err := tx.Exec(`
        INSERT INTO payment_attempts (id,purchase_id,provider,provider_payment_id,idempotency_key,amount_minor,currency,state)
        SELECT ?,p.id,'stripe',r.provider_payment_id,q.request_key,q.amount_minor,q.currency,'pending'
        FROM purchases p JOIN intents i ON i.id=p.intent_id JOIN approved_quotes q ON q.purchase_id=p.id
        JOIN quote_approval_claims claim ON claim.purchase_id=p.id AND claim.intent_id=i.id
        JOIN payment_requests r ON r.request_key=q.request_key AND r.provider_payment_id=?
          AND r.creation_state='provider_confirmed' AND r.request_fingerprint=?
        WHERE p.id=? AND p.state='pending' AND i.merchant_id=q.merchant_id
          AND approved_cart_is_valid(p.id)
          AND cart_respects_intent_products(p.id,i.id)
          AND i.stripe_account_id=q.stripe_account_id AND i.currency=q.currency AND i.max_total_minor>=q.amount_minor
        ON CONFLICT DO NOTHING
    `, uuid.NewString(), payment.ProviderID, fingerprint, purchaseID).Error; err != nil {
			return err
		}
		if boundary != nil {
			boundary("before_attempt_commit")
		}
		return nil
	})
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if boundary != nil {
		boundary("after_attempt_persistence")
	}
	var bound int64
	err = d.WithContext(ctx).Raw(`
        SELECT count(*) FROM payment_attempts WHERE provider='stripe' AND purchase_id=? AND provider_payment_id=?
          AND idempotency_key=? AND amount_minor=? AND currency=?
    `, purchaseID, payment.ProviderID, quote.RequestKey, quote.AmountMinor, quote.Currency).Scan(&bound).Error
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if bound != 1 {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	return payment, nil
}

func approvedCreateRequest(quote ApprovedQuote) provider.CreatePaymentRequest {
	return provider.CreatePaymentRequest{IntentID: quote.PurchaseID, ManualCapture: !quote.SandboxBankDebit, SandboxBankDebit: quote.SandboxBankDebit, AmountMinor: quote.AmountMinor,
		Currency: quote.Currency, IdempotencyKey: quote.RequestKey, MerchantID: quote.MerchantID, CartDigest: quote.RequestFingerprint}
}
