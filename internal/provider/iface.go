package provider

import (
	"context"
	"time"
)

// CreatePaymentRequest is the input to CreatePayment.
type CreatePaymentRequest struct {
	ManualCapture    bool `json:",omitempty"`
	SandboxBankDebit bool `json:",omitempty"`
	IntentID         string
	AmountMinor      int64
	Currency         string
	IdempotencyKey   string
	MerchantID       string
	CartDigest       string
	ApprovalNonce    string
	AgentSessionID   string
}

// PaymentSnapshot is a normalized view of a provider payment object.
type PaymentSnapshot struct {
	ProviderID    string
	Status        string // created, requires_action, processing, succeeded, failed, canceled
	AmountMinor   int64
	Currency      string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	Metadata      map[string]string `json:"-"`
	Raw           []byte            `json:"-"`
	CapturedMinor int64
	CaptureMethod string
}

// RefundRequest is the input to Refund.
type RefundRequest struct {
	PaymentID      string
	AmountMinor    int64
	Reason         string
	IdempotencyKey string
}

// RefundSnapshot is the result of a refund.
type RefundSnapshot struct {
	RefundID    string
	HTTPStatus  int
	ChargeID    string
	Status      string
	AmountMinor int64
	Currency    string
	CreatedAt   time.Time
}

// ProviderEvent is a normalized provider webhook event.
type ProviderEvent struct {
	EventID             string
	AccountID           string
	ChargeID            string
	Type                string
	ProviderID          string
	PaymentID           string
	PaymentStatus       string
	AmountReceivedMinor int64
	ObjectAmountMinor   int64
	Currency            string
	OccurredAt          time.Time
	ReceivedAt          time.Time
	Origin              string // stripe_sandbox, local_simulation, merchant_observation, agent_tool, user_approval
	PayloadDigest       []byte
	SnapshotDigest      []byte
	PayloadRedacted     []byte
	VerifiedSignature   bool
	APIVersion          string
	TestMode            bool
	RequestID           string
}

// PaymentProvider is the provider-neutral adapter interface (ADR-001, B2).
type PaymentProvider interface {
	CreatePayment(ctx context.Context, r CreatePaymentRequest) (PaymentSnapshot, error)
	RetrievePayment(ctx context.Context, providerID string) (PaymentSnapshot, error)
	Refund(ctx context.Context, r RefundRequest) (RefundSnapshot, error)
	VerifyAndDecodeWebhook(raw []byte, signature string) (ProviderEvent, error)
}

// AdapterMeta is returned by provider adapter responses.
type AdapterMeta struct {
	APIVersion     string
	TestMode       bool
	RequestID      string
	IdempotencyKey string
	ObservedAt     time.Time
}

// IsTestMode checks that the provider adapter is operating in test mode.
func (m AdapterMeta) IsTestMode() bool {
	return m.TestMode
}

// CapturedCharge is independently retrieved settlement evidence.
type CapturedCharge struct {
	ID, PaymentStatus, Currency, BalanceID string
	CapturedMinor, RefundedMinor           int64
}

type SettlementBalance struct {
	ID, Object, Source, Currency, Status string
	Type                                 string `json:"type"`
	Category                             string `json:"reporting_category"`
	Amount                               int64
	Fee                                  *int64 `json:",omitempty"`
	Net                                  *int64 `json:",omitempty"`
	AvailableOn                          int64  `json:"available_on"`
}

type SettlementRefund struct {
	ID, Status     string
	Amount         int64
	Balance        *SettlementBalance
	FailureBalance *SettlementBalance `json:",omitempty"`
}

type ChargeSettlement struct {
	Capture SettlementBalance
	Refunds []SettlementRefund
}

type RefundBalanceEvidence struct {
	RefundID, PaymentID, ChargeID, Currency, BalanceID, Category string
	AmountMinor                                                  int64
}

type RefundFailureEvidence struct {
	RefundID, PaymentID, ChargeID, Currency, Status string
	AmountMinor                                     int64
	Debit, Credit                                   *SettlementBalance
}

// DisputeSnapshot is an authenticated provider API read, separate from inbox evidence.
type DisputeSnapshot struct {
	ID, PaymentID, ChargeID, Status, Currency string
	AmountMinor                               int64
	EvidenceDueAt                             time.Time
	Entries                                   []DisputeBalanceEntry
}

type DisputeBalanceEntry struct {
	ID, SourceRef, Currency, Category, Status string
	AmountMinor, FeeMinor, NetMinor           int64
}
