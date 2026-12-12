package intent

import (
	"testing"
	"time"
)

func TestParseIntentValid(t *testing.T) {
	yamlData := []byte(`
schema: intentguard/intent/v0.1
id: purchase_001
buyer:
  approval:
    required: true
    expires_in_seconds: 300
    single_use: true
    binds: cart_hash
merchant:
  allowed: [acct_example_store]
purchase:
  currency: usd
  line_items:
    - product_id: product_123
      max_quantity: 2
  limits:
    max_total: 15000
  tolerance:
    rounding_minor_units: 0
payment:
  max_attempts: 1
  require_idempotency_key: true
fulfillment:
  requires: payment_succeeded
  max_effects_per_payment: 1
imports:
  constraints: []
`)

	it, err := ParseIntent(yamlData)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if it.ID != "purchase_001" {
		t.Errorf("expected id purchase_001, got %s", it.ID)
	}
	if it.Purchase.Currency != "usd" {
		t.Errorf("expected currency usd, got %s", it.Purchase.Currency)
	}
	if it.Purchase.Limits.MaxTotal != 15000 {
		t.Errorf("expected max_total 15000, got %d", it.Purchase.Limits.MaxTotal)
	}
	if len(it.CartDigest) == 0 {
		t.Error("expected cart digest to be computed")
	}
}

func TestParseIntentInvalidSchema(t *testing.T) {
	yamlData := []byte(`
schema: bad/schema
id: purchase_001
buyer:
  approval:
    required: true
    expires_in_seconds: 300
    single_use: true
    binds: cart_hash
merchant:
  allowed: [acct_example_store]
purchase:
  currency: usd
  line_items:
    - product_id: product_123
      max_quantity: 1
  limits:
    max_total: 1000
  tolerance:
    rounding_minor_units: 0
payment:
  max_attempts: 1
  require_idempotency_key: true
fulfillment:
  requires: payment_succeeded
  max_effects_per_payment: 1
imports:
  constraints: []
`)

	_, err := ParseIntent(yamlData)
	if err == nil {
		t.Error("expected error for invalid schema, got nil")
	}
}

func TestParseIntentMissingCurrency(t *testing.T) {
	yamlData := []byte(`
schema: intentguard/intent/v0.1
id: purchase_001
buyer:
  approval:
    required: true
    expires_in_seconds: 300
    single_use: true
    binds: cart_hash
merchant:
  allowed: [acct_example_store]
purchase:
  currency: ""
  line_items:
    - product_id: product_123
      max_quantity: 1
  limits:
    max_total: 1000
  tolerance:
    rounding_minor_units: 0
payment:
  max_attempts: 1
  require_idempotency_key: true
fulfillment:
  requires: payment_succeeded
  max_effects_per_payment: 1
imports:
  constraints: []
`)

	_, err := ParseIntent(yamlData)
	if err == nil {
		t.Error("expected error for missing currency, got nil")
	}
}

func TestCartHashDeterministic(t *testing.T) {
	it := &Intent{
		ID: "p1",
		Purchase: Purchase{
			Currency:  "usd",
			LineItems: []LineItem{{ProductID: "p123", MaxQuantity: 2}},
			Limits:    PurchaseLimits{MaxTotal: 15000},
		},
		Merchant: Merchant{Allowed: []string{"acct_1"}},
	}
	h1 := CartHash(it)
	h2 := CartHash(it)
	if string(h1) != string(h2) {
		t.Error("cart hash should be deterministic")
	}
}

func TestApprovalExpiry(t *testing.T) {
	expiry := ApprovalExpiry(300)
	if expiry.Before(time.Now().UTC()) {
		t.Error("expiry should be in the future")
	}
}
