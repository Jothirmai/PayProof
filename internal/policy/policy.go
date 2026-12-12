package policy

import (
	"context"
	"time"

	"intentguard.ai/internal/intent"
)

// ProposedPayment is a payment proposal from an agent (untrusted until evaluated).
type ProposedPayment struct {
	IntentID          string
	ApprovalID        string
	AgentSessionID    string
	MerchantID        string
	CartDigest        string
	AmountMinor       int64
	Currency          string
	LogicalPurchaseID string
	RequestKey        string // idempotency key for the authorization reservation
}

// PolicyDecision is the output of the policy gateway (allow/deny).
type PolicyDecision struct {
	Decision          string // allow, deny, required_human_approval
	ReasonCode        string
	PolicyVersion     string
	GrantID           string
	ReservedMinor     int64
	EvidenceRefs      []string
	StripeRequestSent bool
}

// AuthorizationGrant is the result of a successful reservation.
type AuthorizationGrant struct {
	GrantID     string
	IntentID    string
	AmountMinor int64
	Currency    string
	ReservedAt  time.Time
	ExpiresAt   time.Time
}

// PolicyEngine evaluates proposed payments against canonical intents and approvals.
// Server-side only — the agent can propose but never decides (ADR-003).
type PolicyEngine interface {
	Evaluate(ctx context.Context, r ProposedPayment) (PolicyDecision, error)
	ReserveAndAuthorize(ctx context.Context, r ProposedPayment) (AuthorizationGrant, error)
	ReleaseReservation(ctx context.Context, grantID string) error
}

// DefaultReasonCodes are stable reason codes for policy decisions.
const (
	ReasonOK                       = "OK"
	ReasonAmountLimitExceeded      = "AMOUNT_LIMIT_EXCEEDED"
	ReasonCumulativeBudgetExceeded = "CUMULATIVE_BUDGET_EXCEEDED"
	ReasonAmountMismatch           = "AMOUNT_MISMATCH"
	ReasonCurrencyMismatch         = "CURRENCY_MISMATCH"
	ReasonMerchantNotAllowed       = "MERCHANT_NOT_ALLOWED"
	ReasonCartDigestMismatch       = "CART_DIGEST_MISMATCH"
	ReasonApprovalMissing          = "APPROVAL_MISSING"
	ReasonApprovalExpired          = "APPROVAL_EXPIRED"
	ReasonApprovalRevoked          = "APPROVAL_REVOKED"
	ReasonApprovalAlreadyConsumed  = "APPROVAL_ALREADY_CONSUMED"
	ReasonApprovalAlreadyReserved  = "APPROVAL_ALREADY_RESERVED"
	ReasonSessionMismatch          = "SESSION_MISMATCH"
	ReasonSessionInactive          = "SESSION_INACTIVE"
	ReasonStaleTerms               = "STALE_TERMS"
	ReasonPurchaseAlreadyReserved  = "PURCHASE_ALREADY_RESERVED"
	ReasonCumulativeLimitExceeded  = "CUMULATIVE_LIMIT_EXCEEDED"
	ReasonTaintUntrustedToolOutput = "TAINT_UNTRUSTED_TOOL_OUTPUT"
	ReasonUnknownProviderOutcome   = "UNKNOWN_PROVIDER_OUTCOME"
)

// PolicyVersion is the current policy version.
const PolicyVersion = "v1"

// AllowedTool is an allowlisted agent tool.
type AllowedTool string

const (
	ToolCatalogSearch    AllowedTool = "catalog.search"
	ToolCartPropose      AllowedTool = "cart.propose"
	ToolApprovalRequest  AllowedTool = "approval.request"
	ToolPaymentAuthorize AllowedTool = "payment.authorize"
	ToolPaymentExecute   AllowedTool = "payment.execute"
	ToolReceiptInspect   AllowedTool = "receipt.inspect"
)

// IsAllowlisted checks if a tool is in the allowlist.
func IsAllowlisted(tool AllowedTool) bool {
	switch tool {
	case ToolCatalogSearch, ToolCartPropose, ToolApprovalRequest, ToolPaymentAuthorize, ToolPaymentExecute, ToolReceiptInspect:
		return true
	}
	return false
}

// IntentToProposal converts an intent to a proposed payment request.
func IntentToProposal(it *intent.Intent, approvalID, agentSessionID, merchantID, logicalPurchaseID, requestKey string) ProposedPayment {
	return ProposedPayment{
		IntentID:          it.ID,
		ApprovalID:        approvalID,
		AgentSessionID:    agentSessionID,
		MerchantID:        merchantID,
		CartDigest:        it.CartDigestHex(),
		AmountMinor:       it.Purchase.Limits.MaxTotal,
		Currency:          it.Purchase.Currency,
		LogicalPurchaseID: logicalPurchaseID,
		RequestKey:        requestKey,
	}
}
