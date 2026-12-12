// Local AgentTrust demonstration with mock proposals and a fake payment provider.
package main

import (
	"context"
	"fmt"
	"log"

	"intentguard.ai/internal/approval"
	"intentguard.ai/internal/intent"
	"intentguard.ai/internal/policy"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

// MockClaudeAgent simulates Claude proposing allowlisted tool calls.
// In production, this would call the Anthropic API with strict budgets.
type MockClaudeAgent struct {
	proposals []policy.ProposedPayment
}

// ProposeToolCall generates a payment proposal from the agent (untrusted).
func (a *MockClaudeAgent) ProposeToolCall(it *intent.Intent, amountMinor int64, merchantID string) policy.ProposedPayment {
	return policy.ProposedPayment{
		IntentID:          it.ID,
		AgentSessionID:    "session-01",
		MerchantID:        merchantID,
		CartDigest:        it.CartDigestHex(),
		AmountMinor:       amountMinor,
		Currency:          it.Purchase.Currency,
		LogicalPurchaseID: "purchase-001",
		RequestKey:        "purchase-001-key",
	}
}

func main() {
	// Load the canonical intent (user-approved)
	it, err := intent.ParseIntent([]byte(`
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
    max_total: 3000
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
`))
	if err != nil {
		log.Fatalf("parse intent: %v", err)
	}

	grant := approval.NewApproval(it.ID, "acct_example_store", "usd", 3000, it.CartDigest, 300, true)
	if err := grant.Grant(); err != nil {
		log.Fatal(err)
	}
	gateway, err := policy.NewSingleUseGateway(it, *grant, "session-01", "purchase-001", 2500)
	if err != nil {
		log.Fatal(err)
	}
	fake := stripe.NewFakeProvider("local-demo")
	agent := &MockClaudeAgent{}
	for _, scene := range []struct {
		amount   int64
		merchant string
		want     string
	}{
		{4500, "acct_example_store", policy.ReasonAmountLimitExceeded},
		{2500, "acct_unapproved", policy.ReasonMerchantNotAllowed},
		{2500, "acct_example_store", policy.ReasonOK},
		{2500, "acct_example_store", policy.ReasonApprovalAlreadyConsumed},
	} {
		p := agent.ProposeToolCall(it, scene.amount, scene.merchant)
		p.ApprovalID = grant.ID
		decision := gateway.Authorize(p)
		if decision.ReasonCode != scene.want {
			log.Fatalf("unexpected policy decision: %s", decision.ReasonCode)
		}
		if decision.Decision == "allow" {
			_, err := fake.CreatePayment(context.Background(), provider.CreatePaymentRequest{
				IntentID: p.IntentID, AmountMinor: p.AmountMinor, Currency: p.Currency,
				MerchantID: p.MerchantID, CartDigest: p.CartDigest, IdempotencyKey: p.RequestKey,
				AgentSessionID: p.AgentSessionID,
			})
			if err != nil {
				log.Fatal(err)
			}
		}
		fmt.Printf("amount=%d decision=%s reason=%s fake_payments=%d\n", p.AmountMinor, decision.Decision, decision.ReasonCode, fake.GetPaymentCount())
	}
	if fake.GetPaymentCount() != 1 {
		log.Fatal("expected exactly one simulated payment")
	}
}
