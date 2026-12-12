package db

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"intentguard.ai/internal/provider"
)

const payProofCheckoutKeyPrefix = "payproof-checkout-"

var ErrPayProofGrant = errors.New("checkout requires an active PayProof grant")

type payProofAuthority struct {
	scope, controller, grant uuid.UUID
}

type payProofAuthorityKey struct{}

type PayProofCheckout struct {
	PurchaseID        uuid.UUID `json:"purchase_id"`
	LogicalPurchaseID uuid.UUID `json:"logical_purchase_id"`
	GrantID           uuid.UUID `json:"grant_id"`
}

type PayProofCheckoutStatus struct {
	PayProofCheckout
	ReservedMinor int64  `json:"reserved_minor"`
	ProviderID    string `json:"provider_payment_id,omitempty"`
	CapturedMinor int64  `json:"captured_minor"`
	State         string `json:"state"`
}

// PayProofCheckoutState is a local read scoped to the original controller. Its
// captured amount comes from committed webhook evidence, not a provider GET.
func (d *DB) PayProofCheckoutState(ctx context.Context, scope, controller, grant uuid.UUID) (PayProofCheckoutStatus, error) {
	var status PayProofCheckoutStatus
	selected := d.WithContext(ctx).Raw(`
		SELECT b.purchase_id,d.logical_purchase_id,b.grant_id,d.reserved_minor,
			COALESCE(r.provider_payment_id,'') AS provider_id,COALESCE(c.amount_minor,0) AS captured_minor,
			CASE WHEN c.purchase_id IS NOT NULL THEN 'capture_recorded'
				WHEN NULLIF(r.provider_payment_id,'') IS NOT NULL THEN 'provider_object_recorded'
				WHEN r.request_key IS NOT NULL THEN r.creation_state ELSE 'prepared' END AS state
		FROM at_checkout_bindings b
		JOIN at_payment_decisions d ON d.scope_id=b.scope_id AND d.grant_id=b.grant_id
		LEFT JOIN payment_requests r ON r.request_key=b.request_key
		LEFT JOIN single_use_capture_consumption c ON c.purchase_id=b.purchase_id
		WHERE b.scope_id=? AND d.controller_id=? AND b.grant_id=?`, scope, controller, grant).Scan(&status)
	if selected.Error != nil {
		return status, selected.Error
	}
	if selected.RowsAffected != 1 {
		return status, ErrPayProofGrant
	}
	return status, nil
}

// DispatchPayProofPayment permits only the full server-reserved capture amount.
func (d *DB) DispatchPayProofPayment(ctx context.Context, api authorizedDispatchProvider, scope, controller, grant uuid.UUID, operation string) (provider.PaymentSnapshot, error) {
	if operation != "confirm" && operation != "capture" {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	checkout, err := d.PayProofCheckoutState(ctx, scope, controller, grant)
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if checkout.ProviderID == "" {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	amount := int64(0)
	if operation == "capture" {
		amount = checkout.ReservedMinor
	}
	ctx = context.WithValue(ctx, payProofAuthorityKey{}, payProofAuthority{scope, controller, grant})
	return d.DispatchApprovedPayment(ctx, api, checkout.PurchaseID.String(), operation, amount)
}

// PreparePayProofCheckout is an owner-side bridge into the existing sealed
// quote writer. No provider I/O occurs. The caller authenticates the controller.
func (d *DB) PreparePayProofCheckout(ctx context.Context, scope, controller, grant uuid.UUID) (PayProofCheckout, error) {
	var result PayProofCheckout
	if scope == uuid.Nil || controller == uuid.Nil || grant == uuid.Nil {
		return result, ErrPayProofGrant
	}
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var owner bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM pg_class WHERE oid='approved_quotes'::regclass
			AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user))`).Scan(&owner).Error; err != nil {
			return err
		}
		if !owner {
			return ErrTrustedOperatorRequired
		}
		var binding struct {
			SessionID, LogicalPurchaseID uuid.UUID
			ExpiresAt                    time.Time
			Terms                        string
		}
		selected := tx.Raw(`
			SELECT d.session_id,d.logical_purchase_id,LEAST(d.expires_at,s.expires_at,b.expires_at,i.expires_at) AS expires_at,i.terms::text AS terms
			FROM at_payment_decisions d
			JOIN at_intent_snapshots i ON i.scope_id=d.scope_id AND i.id=d.intent_id
			JOIN at_sessions s ON s.scope_id=d.scope_id AND s.id=d.session_id
			JOIN at_approval_bindings b ON b.scope_id=d.scope_id AND b.id=d.approval_id
			WHERE d.scope_id=? AND d.controller_id=? AND d.grant_id=? FOR UPDATE OF s`,
			scope, controller, grant).Scan(&binding)
		if selected.Error != nil {
			return selected.Error
		}
		var active bool
		if selected.RowsAffected != 1 {
			return ErrPayProofGrant
		}
		if err := tx.Raw(`SELECT payproof_grant_current(?::uuid,?::uuid,?::uuid)`,
			scope, controller, grant).Scan(&active).Error; err != nil {
			return err
		}
		if !active {
			return ErrPayProofGrant
		}
		result.LogicalPurchaseID, result.GrantID = binding.LogicalPurchaseID, grant
		var saved struct{ PurchaseID uuid.UUID }
		existing := tx.Raw(`SELECT purchase_id FROM at_checkout_bindings WHERE scope_id=? AND grant_id=?`, scope, grant).Scan(&saved)
		if existing.Error != nil {
			return existing.Error
		}
		if existing.RowsAffected == 1 {
			result.PurchaseID = saved.PurchaseID
			return nil
		}

		var terms struct {
			MerchantID    string            `json:"merchant_id"`
			StripeAccount string            `json:"stripe_account_id"`
			Currency      string            `json:"currency"`
			AmountMinor   int64             `json:"amount_minor"`
			Components    PayableComponents `json:"components"`
			Lines         []QuoteLine       `json:"lines"`
		}
		if err := json.Unmarshal([]byte(binding.Terms), &terms); err != nil {
			return err
		}
		intentID := uuid.New()
		result.PurchaseID = uuid.New()
		written := tx.Exec(`
			INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at,stripe_account_id)
			SELECT ?,?,?,?,?,i.terms_digest,'APPROVED',?,?
			FROM at_payment_decisions d JOIN at_intent_snapshots i ON i.scope_id=d.scope_id AND i.id=d.intent_id
			WHERE d.scope_id=? AND d.grant_id=?`, intentID, binding.SessionID.String(), terms.MerchantID, terms.Currency,
			terms.AmountMinor, binding.ExpiresAt, terms.StripeAccount, scope, grant)
		if written.Error != nil {
			return written.Error
		}
		if written.RowsAffected != 1 {
			return ErrPayProofGrant
		}
		if err := tx.Exec(`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,?,'pending')`,
			result.PurchaseID, intentID, binding.LogicalPurchaseID.String()).Error; err != nil {
			return err
		}
		for _, line := range terms.Lines {
			if err := tx.Exec(`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,?,?)`,
				intentID, line.ItemID, line.Quantity).Error; err != nil {
				return err
			}
		}
		// The core writer retains its owner check and writes the same cart seal
		// and single-use claim as a legacy managed checkout.
		quote, err := (&DB{DB: tx}).ApproveQuote(ctx, QuoteApproval{
			PurchaseID: result.PurchaseID.String(), RequestKey: payProofCheckoutKeyPrefix + hex.EncodeToString(grant[:]),
			Lines: terms.Lines, PayableComponents: terms.Components, ExpiresAt: binding.ExpiresAt,
		})
		if err != nil {
			return err
		}
		if quote.AmountMinor != terms.AmountMinor || quote.MerchantID != terms.MerchantID ||
			quote.Currency != terms.Currency || quote.StripeAccountID != terms.StripeAccount {
			return ErrPayProofGrant
		}
		return tx.Exec(`INSERT INTO at_checkout_bindings(scope_id,grant_id,purchase_id,core_intent_id) VALUES (?,?,?,?)`,
			scope, grant, result.PurchaseID, intentID).Error
	})
	if err != nil {
		return PayProofCheckout{}, err
	}
	return result, nil
}

// RequestPayProofCheckout prepares or resumes the existing unconfirmed
// checkout for an authenticated controller and grant.
func (d *DB) RequestPayProofCheckout(ctx context.Context, api quoteProvider, scope, controller, grant uuid.UUID) (provider.PaymentSnapshot, error) {
	binding, err := d.PreparePayProofCheckout(ctx, scope, controller, grant)
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	ctx = context.WithValue(ctx, payProofAuthorityKey{}, payProofAuthority{scope, controller, grant})
	return d.RequestApprovedPayment(ctx, api, binding.PurchaseID.String())
}

func payProofCheckoutMarked(tx *gorm.DB, purchase string) (bool, error) {
	// Older core installations can serve legacy purchases before installing
	// the additive PayProof bridge. They cannot contain a PayProof binding.
	var installed bool
	if err := tx.Raw(`SELECT to_regprocedure('payproof_checkout_marked(uuid)') IS NOT NULL`).Scan(&installed).Error; err != nil || !installed {
		return false, err
	}
	var marked bool
	err := tx.Raw(`SELECT payproof_checkout_marked(?::uuid)`, purchase).Scan(&marked).Error
	return marked, err
}

func rejectPayProofCheckout(tx *gorm.DB, purchase string) error {
	marked, err := payProofCheckoutMarked(tx, purchase)
	if err != nil {
		return err
	}
	if marked {
		return ErrPayProofGrant
	}
	return nil
}

func requirePayProofCheckout(tx *gorm.DB, purchase string, authority payProofAuthority, lock bool) error {
	var allowed bool
	err := tx.Raw(`SELECT payproof_checkout_allowed(?::uuid,?::uuid,?::uuid,?::uuid,?)`,
		purchase, authority.scope, authority.controller, authority.grant, lock).Scan(&allowed).Error
	if err != nil {
		return err
	}
	if !allowed {
		return ErrPayProofGrant
	}
	return nil
}
