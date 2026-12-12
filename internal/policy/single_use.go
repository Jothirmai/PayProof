package policy

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"

	"intentguard.ai/internal/approval"
	"intentguard.ai/internal/intent"
)

// SingleUseGateway authorizes one locally approved quote for one agent session.
type SingleUseGateway struct {
	mu           sync.Mutex
	approval     approval.Approval
	session      string
	purchase     string
	quotedAmount int64
}

func NewSingleUseGateway(it *intent.Intent, grant approval.Approval, session, purchase string, quotedAmount int64) (*SingleUseGateway, error) {
	if it == nil || it.Validate() != nil || session == "" || purchase == "" ||
		grant.ID == "" || grant.Status != approval.StatusGranted || grant.IsExpired() ||
		!grant.SingleUse || !it.Buyer.Approval.SingleUse || grant.IntentID != it.ID ||
		!bytes.Equal(grant.CartDigest, it.CartDigest) ||
		!slices.Contains(it.Merchant.Allowed, grant.MerchantID) ||
		grant.Currency != it.Purchase.Currency || grant.AmountMinor <= 0 ||
		grant.AmountMinor > it.Purchase.Limits.MaxTotal || quotedAmount <= 0 || quotedAmount > grant.AmountMinor {
		return nil, fmt.Errorf("approval does not authorize the supplied quote")
	}
	grant.CartDigest = bytes.Clone(grant.CartDigest)
	return &SingleUseGateway{approval: grant, session: session, purchase: purchase, quotedAmount: quotedAmount}, nil
}

// Authorize consumes the local approval before handing an allowed decision to the caller.
func (g *SingleUseGateway) Authorize(p ProposedPayment) PolicyDecision {
	g.mu.Lock()
	defer g.mu.Unlock()

	a := &g.approval
	result := PolicyDecision{Decision: "deny", PolicyVersion: PolicyVersion}
	switch {
	case p.ApprovalID != a.ID || p.IntentID != a.IntentID || p.AgentSessionID != g.session || p.LogicalPurchaseID != g.purchase || p.RequestKey == "":
		result.ReasonCode = ReasonApprovalMissing
	case p.AmountMinor <= 0 || p.AmountMinor > a.AmountMinor:
		result.ReasonCode = ReasonAmountLimitExceeded
	case p.MerchantID != a.MerchantID:
		result.ReasonCode = ReasonMerchantNotAllowed
	case p.Currency != a.Currency:
		result.ReasonCode = ReasonCurrencyMismatch
	case p.CartDigest != hex.EncodeToString(a.CartDigest) || p.AmountMinor != g.quotedAmount:
		result.ReasonCode = ReasonCartDigestMismatch
	case a.IsExpired():
		result.ReasonCode = ReasonApprovalExpired
	case a.Status != approval.StatusGranted:
		result.ReasonCode = ReasonApprovalAlreadyConsumed
	default:
		if a.Reserve() != nil || a.Consume() != nil {
			result.ReasonCode = ReasonApprovalAlreadyConsumed
			return result
		}
		result.Decision = "allow"
		result.ReasonCode = ReasonOK
		result.ReservedMinor = p.AmountMinor
		result.GrantID = a.ID
	}
	return result
}
