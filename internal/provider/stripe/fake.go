package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"sync"
	"time"

	"intentguard.ai/internal/provider"
)

// FakeProvider is an in-memory Stripe test-mode adapter for development and CI.
// It implements provider.PaymentProvider without calling the real Stripe API.
type FakeProvider struct {
	mu              sync.Mutex
	paymentRequests map[string]provider.CreatePaymentRequest
	payments        map[string]provider.PaymentSnapshot
	refunds         map[string]provider.RefundSnapshot
	events          map[string]provider.ProviderEvent
	webhookSecret   string
	apiVersion      string
	testMode        bool
}

// NewFakeProvider creates a fake Stripe adapter operating in test mode.
func NewFakeProvider(webhookSecret string) *FakeProvider {
	return &FakeProvider{
		paymentRequests: make(map[string]provider.CreatePaymentRequest),
		payments:        make(map[string]provider.PaymentSnapshot),
		refunds:         make(map[string]provider.RefundSnapshot),
		events:          make(map[string]provider.ProviderEvent),
		webhookSecret:   webhookSecret,
		apiVersion:      "2024-06-20",
		testMode:        true,
	}
}

// CreatePayment creates a test-mode payment intent.
func (f *FakeProvider) CreatePayment(ctx context.Context, r provider.CreatePaymentRequest) (provider.PaymentSnapshot, error) {
	select {
	case <-ctx.Done():
		return provider.PaymentSnapshot{}, ctx.Err()
	default:
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if r.IdempotencyKey == "" || r.AmountMinor <= 0 || r.Currency == "" {
		return provider.PaymentSnapshot{}, fmt.Errorf("idempotency key, positive amount and currency required")
	}
	id := fmt.Sprintf("pi_fake_%s", r.IdempotencyKey)
	if previous, ok := f.paymentRequests[id]; ok {
		if previous != r {
			return provider.PaymentSnapshot{}, fmt.Errorf("idempotency key reused with different parameters")
		}
		snapshot := f.payments[id]
		snapshot.Metadata = maps.Clone(snapshot.Metadata)
		return snapshot, nil
	}
	snapshot := provider.PaymentSnapshot{
		ProviderID:  id,
		Status:      "succeeded",
		AmountMinor: r.AmountMinor,
		Currency:    r.Currency,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
		Metadata: map[string]string{
			"intent_id":      r.IntentID,
			"merchant_id":    r.MerchantID,
			"cart_digest":    r.CartDigest,
			"approval_nonce": r.ApprovalNonce,
		},
	}
	if r.ManualCapture {
		snapshot.CaptureMethod = "manual"
	}
	f.payments[id] = snapshot
	f.paymentRequests[id] = r
	snapshot.Metadata = maps.Clone(snapshot.Metadata)

	return snapshot, nil
}

// RetrievePayment returns a previously created payment.
func (f *FakeProvider) RetrievePayment(ctx context.Context, providerID string) (provider.PaymentSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	snapshot, ok := f.payments[providerID]
	if !ok {
		return provider.PaymentSnapshot{}, fmt.Errorf("payment %s not found", providerID)
	}
	snapshot.Metadata = maps.Clone(snapshot.Metadata)
	return snapshot, nil
}

// Refund records a refund in the fake provider.
func (f *FakeProvider) Refund(ctx context.Context, r provider.RefundRequest) (provider.RefundSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	id := fmt.Sprintf("re_fake_%s", r.IdempotencyKey)
	snapshot := provider.RefundSnapshot{
		RefundID:    id,
		Status:      "succeeded",
		AmountMinor: r.AmountMinor,
		Currency:    "usd",
		CreatedAt:   time.Now().UTC(),
	}
	f.refunds[id] = snapshot
	return snapshot, nil
}

// VerifyAndDecodeWebhook verifies a Stripe webhook signature against the raw body.
func (f *FakeProvider) VerifyAndDecodeWebhook(raw []byte, signature string) (provider.ProviderEvent, error) {
	if !f.verifySignature(raw, signature) {
		return provider.ProviderEvent{}, fmt.Errorf("invalid webhook signature")
	}

	sum := sha256.Sum256(raw)
	event := provider.ProviderEvent{
		EventID:           "evt_fake_" + hex.EncodeToString(sum[:]),
		Type:              "payment_intent.succeeded",
		ProviderID:        "pi_fake",
		OccurredAt:        time.Now().UTC(),
		ReceivedAt:        time.Now().UTC(),
		Origin:            "local_simulation",
		PayloadDigest:     sha256Sum(raw),
		PayloadRedacted:   redact(raw),
		VerifiedSignature: true,
		APIVersion:        f.apiVersion,
		TestMode:          f.testMode,
		RequestID:         "req_fake",
	}
	f.mu.Lock()
	f.events[event.EventID] = event
	f.mu.Unlock()

	return event, nil
}

// verifySignature checks the Stripe webhook signature (simplified HMAC).
func (f *FakeProvider) verifySignature(raw []byte, signature string) bool {
	if f.webhookSecret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(f.webhookSecret))
	mac.Write(raw)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(signature), []byte(expected))
}

func sha256Sum(data []byte) []byte {
	h := sha256.Sum256(data)
	return h[:]
}

func redact(data []byte) []byte {
	// In a real implementation, strip PANs, API keys, emails.
	return []byte("redacted")
}

// GetPaymentCount returns the number of payments (for test assertions).
func (f *FakeProvider) GetPaymentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.payments)
}

// GetEventCount returns the number of events (for test assertions).
func (f *FakeProvider) GetEventCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

// Ensure FakeProvider implements provider.PaymentProvider.
var _ provider.PaymentProvider = (*FakeProvider)(nil)
