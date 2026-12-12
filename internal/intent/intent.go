package intent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
)

// SchemaVersion is the current intent specification schema version.
const SchemaVersion = "intentguard/intent/v0.1"

// Intent represents a canonical, user-approved purchase intent.
// This is the authority for permitted spend (Part I, Section 5).
type Intent struct {
	Schema      string      `yaml:"schema" json:"schema"`
	ID          string      `yaml:"id" json:"id"`
	Buyer       Buyer       `yaml:"buyer" json:"buyer"`
	Merchant    Merchant    `yaml:"merchant" json:"merchant"`
	Purchase    Purchase    `yaml:"purchase" json:"purchase"`
	Payment     Payment     `yaml:"payment" json:"payment"`
	Fulfillment Fulfillment `yaml:"fulfillment" json:"fulfillment"`
	Imports     Imports     `yaml:"imports" json:"imports"`

	// Computed at validation time
	CartDigest []byte `yaml:"-" json:"cart_digest,omitempty"`
}

// Buyer represents the human/business approver.
type Buyer struct {
	Approval Approval `yaml:"approval" json:"approval"`
}

// Approval defines the approval constraints.
type Approval struct {
	Required         bool   `yaml:"required" json:"required"`
	ExpiresInSeconds int64  `yaml:"expires_in_seconds" json:"expires_in_seconds"`
	SingleUse        bool   `yaml:"single_use" json:"single_use"`
	Binds            string `yaml:"binds" json:"binds"` // e.g. "cart_hash"
}

// Merchant defines allowed merchant/seller accounts.
type Merchant struct {
	Allowed []string `yaml:"allowed" json:"allowed"`
}

// Purchase defines what is being purchased.
type Purchase struct {
	Currency  string         `yaml:"currency" json:"currency"`
	LineItems []LineItem     `yaml:"line_items" json:"line_items"`
	Limits    PurchaseLimits `yaml:"limits" json:"limits"`
	Tolerance Tolerance      `yaml:"tolerance" json:"tolerance"`
}

// LineItem is a single product line in the approved cart.
type LineItem struct {
	ProductID   string `yaml:"product_id" json:"product_id"`
	MaxQuantity int    `yaml:"max_quantity" json:"max_quantity"`
}

// PurchaseLimits defines spend limits.
type PurchaseLimits struct {
	MaxTotal int64 `yaml:"max_total" json:"max_total"` // minor units, includes tax+shipping
}

// Tolerance defines allowed deviations (declared tolerances only).
type Tolerance struct {
	RoundingMinorUnits int64 `yaml:"rounding_minor_units" json:"rounding_minor_units"`
}

// Payment defines payment constraints.
type Payment struct {
	MaxAttempts           int  `yaml:"max_attempts" json:"max_attempts"`
	RequireIdempotencyKey bool `yaml:"require_idempotency_key" json:"require_idempotency_key"`
}

// Fulfillment defines fulfillment constraints.
type Fulfillment struct {
	Requires             string `yaml:"requires" json:"requires"` // e.g. "payment_succeeded"
	MaxEffectsPerPayment int    `yaml:"max_effects_per_payment" json:"max_effects_per_payment"`
}

// Imports references external constraint types (Verifiable Intent, etc.).
type Imports struct {
	Constraints []string `yaml:"constraints" json:"constraints"`
}

// ValidationError describes why an intent is invalid.
type ValidationError struct {
	Field string
	Msg   string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("intent.%s: %s", e.Field, e.Msg)
}

// ParseIntent parses a YAML intent document.
func ParseIntent(data []byte) (*Intent, error) {
	var it Intent
	if err := yaml.Unmarshal(data, &it); err != nil {
		return nil, fmt.Errorf("parse intent: %w", err)
	}
	if err := it.Validate(); err != nil {
		return nil, err
	}
	return &it, nil
}

// Validate checks the intent for required fields and consistency.
func (it *Intent) Validate() error {
	if it.Schema != SchemaVersion {
		return &ValidationError{Field: "schema", Msg: fmt.Sprintf("expected %s, got %s", SchemaVersion, it.Schema)}
	}
	if it.ID == "" {
		return &ValidationError{Field: "id", Msg: "intent id is required"}
	}
	if it.Buyer.Appraisal().Required && it.Buyer.Approval.ExpiresInSeconds <= 0 {
		return &ValidationError{Field: "buyer.approval.expires_in_seconds", Msg: "must be positive when approval required"}
	}
	if it.Merchant.Allowed == nil || len(it.Merchant.Allowed) == 0 {
		return &ValidationError{Field: "merchant.allowed", Msg: "at least one allowed merchant required"}
	}
	if it.Purchase.Currency == "" {
		return &ValidationError{Field: "purchase.currency", Msg: "currency is required"}
	}
	if len(it.Purchase.LineItems) == 0 {
		return &ValidationError{Field: "purchase.line_items", Msg: "at least one line item required"}
	}
	if it.Purchase.Limits.MaxTotal <= 0 {
		return &ValidationError{Field: "purchase.limits.max_total", Msg: "must be positive (minor units)"}
	}
	if it.Payment.RequireIdempotencyKey && it.Payment.MaxAttempts <= 0 {
		return &ValidationError{Field: "payment.max_attempts", Msg: "must be positive when idempotency required"}
	}
	if it.Fulfillment.MaxEffectsPerPayment <= 0 {
		return &ValidationError{Field: "fulfillment.max_effects_per_payment", Msg: "must be positive"}
	}

	// Compute cart digest (BND-03 binding)
	it.CartDigest = CartHash(it)
	return nil
}

// Appraisal returns whether approval is required.
func (b Buyer) Appraisal() Approval { return b.Approval }

// CartHash computes the canonical SHA-256 digest of the approved cart.
// Any later payment object must be derivable from this hash or be rejected (BND-03).
func CartHash(it *Intent) []byte {
	h := sha256.New()
	h.Write([]byte(it.ID))
	h.Write([]byte(it.Purchase.Currency))
	h.Write([]byte(it.Merchant.Allowed[0]))
	for _, li := range it.Purchase.LineItems {
		h.Write([]byte(li.ProductID))
		h.Write([]byte(fmt.Sprintf("%d", li.MaxQuantity)))
	}
	h.Write([]byte(fmt.Sprintf("%d", it.Purchase.Limits.MaxTotal)))
	return h.Sum(nil)
}

// CartDigestHex returns the hex-encoded cart digest.
func (it *Intent) CartDigestHex() string {
	if len(it.CartDigest) == 0 {
		it.CartDigest = CartHash(it)
	}
	return hex.EncodeToString(it.CartDigest)
}

// ApprovalExpiry returns the absolute expiry time for an approval granted now.
func ApprovalExpiry(seconds int64) time.Time {
	return time.Now().UTC().Add(time.Duration(seconds) * time.Second)
}

// NewIntentID generates a new intent ID.
func NewIntentID() string {
	return uuid.New().String()
}
