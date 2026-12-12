package stripe

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"intentguard.ai/internal/provider"
)

// SandboxCheckout records a non-secret correlation marker on each payment.
type SandboxCheckout struct{ *SandboxProvider }

// CheckoutWireGuarded identifies the adapter that checks the managed request
// gate before it can send a create request.
func (s SandboxCheckout) CheckoutWireGuarded() bool { return true }

// SupportsCheckoutReplay uses Stripe API v1's minimum idempotency retention.
func (s SandboxCheckout) SupportsCheckoutReplay() bool { return true }

func requestMarker(key string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(key))) }

// ErrCheckoutMarkerMismatch means Stripe returned the requested object but it
// carries a different checkout marker. A failed read does not imply a mismatch.
var ErrCheckoutMarkerMismatch = errors.New("checkout marker did not match individual PaymentIntent readback")

// ErrConflictingCheckoutMarkers identifies affirmative evidence of more than one object.
var ErrConflictingCheckoutMarkers = errors.New("multiple objects carry the checkout marker")

func (s SandboxCheckout) CreatePayment(ctx context.Context, r provider.CreatePaymentRequest) (provider.PaymentSnapshot, error) {
	if r.AmountMinor <= 0 || !currencyPattern.MatchString(r.Currency) || r.IdempotencyKey == "" {
		return provider.PaymentSnapshot{}, fmt.Errorf("valid amount, currency and idempotency key required")
	}
	form := url.Values{
		"amount":                        {strconv.FormatInt(r.AmountMinor, 10)},
		"currency":                      {r.Currency},
		"metadata[intentguard_request]": {requestMarker(r.IdempotencyKey)},
	}
	if r.ManualCapture {
		form.Set("capture_method", "manual")
	}
	if r.SandboxBankDebit {
		rail := SandboxBankDebitType(r.Currency)
		if r.ManualCapture || rail == "" {
			return provider.PaymentSnapshot{}, fmt.Errorf("sandbox bank debit requires automatic capture and a supported fixture currency")
		}
		form.Set("capture_method", "automatic")
		form.Set("payment_method_types[]", rail)
	}
	var result paymentObject
	if err := s.request(ctx, http.MethodPost, "/v1/payment_intents", r.IdempotencyKey, form, &result); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if result.Metadata["intentguard_request"] != form.Get("metadata[intentguard_request]") ||
		result.Status != "requires_payment_method" || result.LatestCharge != "" || result.AmountReceived != 0 {
		return provider.PaymentSnapshot{}, fmt.Errorf("checkout creation did not return the original unconfirmed PaymentIntent")
	}
	return result.snapshot()
}

func SandboxBankDebitType(currency string) string {
	switch currency {
	case "usd":
		return "us_bank_account"
	case "eur":
		return "sepa_debit"
	default:
		return ""
	}
}

func SandboxBankDebitConfirmation(currency string) url.Values {
	var method string
	switch currency {
	case "usd":
		method = "pm_usBankAccount_insufficientFunds"
	case "eur":
		method = "pm_sepaDebit_failedDelayed_de"
	default:
		return nil
	}
	return url.Values{
		"payment_method": {method},
		"mandate_data[customer_acceptance][type]":               {"online"},
		"mandate_data[customer_acceptance][online][ip_address]": {"127.0.0.1"},
		"mandate_data[customer_acceptance][online][user_agent]": {"IntentGuard-LCY09-Sandbox/1"},
	}
}

// ConfirmSandboxBankDebit selects a fixed failing test method for the sealed currency.
func (s SandboxCheckout) ConfirmSandboxBankDebit(ctx context.Context, id, key, currency string) (provider.PaymentSnapshot, error) {
	form := SandboxBankDebitConfirmation(currency)
	if !paymentIDPattern.MatchString(id) || key == "" || form == nil {
		return provider.PaymentSnapshot{}, fmt.Errorf("invalid sandbox bank debit identity or fixture currency")
	}
	var result paymentObject
	if err := s.request(ctx, http.MethodPost, "/v1/payment_intents/"+id+"/confirm", key, form, &result); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if result.ID != id || result.Currency != currency || result.CaptureMethod != "automatic" {
		return provider.PaymentSnapshot{}, fmt.Errorf("confirmation did not match the automatic debit")
	}
	return result.snapshot()
}

func SandboxCardPaymentMethod(fixture string) string {
	switch fixture {
	case "decline":
		return "pm_card_visa_chargeDeclined"
	case "pending_refund":
		return "pm_card_pendingRefund"
	case "late_refund":
		return "pm_card_refundFail"
	case "appeal":
		return "pm_card_createDisputeProductNotReceived"
	case "available_balance":
		return "pm_card_bypassPending"
	default:
		return ""
	}
}

func (s SandboxCheckout) ConfirmSandboxFixtureCard(ctx context.Context, id, key, fixture string) (provider.PaymentSnapshot, error) {
	method := SandboxCardPaymentMethod(fixture)
	if method == "" {
		return provider.PaymentSnapshot{}, fmt.Errorf("unsupported sandbox card fixture")
	}
	return s.confirmTestMethod(ctx, id, key, method)
}

func (s SandboxCheckout) FindPaymentByRequestKey(ctx context.Context, key string) (provider.PaymentSnapshot, bool, error) {
	marker := requestMarker(key)
	query := url.Values{"query": {fmt.Sprintf("metadata['intentguard_request']:'%s'", marker)}, "limit": {"2"}}
	var result struct {
		Data    []paymentObject `json:"data"`
		HasMore bool            `json:"has_more"`
	}
	if err := s.request(ctx, http.MethodGet, "/v1/payment_intents/search?"+query.Encode(), "", nil, &result); err != nil {
		return provider.PaymentSnapshot{}, false, err
	}
	if result.HasMore || len(result.Data) > 1 {
		return provider.PaymentSnapshot{}, false, fmt.Errorf("multiple payments matched the checkout request")
	}
	if len(result.Data) == 0 {
		return provider.PaymentSnapshot{}, false, nil
	}
	if result.Data[0].Metadata["intentguard_request"] != marker {
		return provider.PaymentSnapshot{}, false, fmt.Errorf("payment search result does not match the checkout request")
	}
	payment, err := result.Data[0].snapshot()
	return payment, err == nil, err
}

// FindPaymentInCreationWindow scans the account's regular list endpoint to
// recover affirmative evidence while the metadata search index is delayed.
func (s SandboxCheckout) FindPaymentInCreationWindow(ctx context.Context, key string, earliest, latest time.Time) (provider.PaymentSnapshot, bool, error) {
	if key == "" || earliest.IsZero() || latest.Before(earliest) || latest.Sub(earliest) > 25*time.Hour {
		return provider.PaymentSnapshot{}, false, fmt.Errorf("invalid checkout readback window")
	}
	marker := requestMarker(key)
	query := url.Values{"limit": {"100"}, "created[gte]": {strconv.FormatInt(earliest.Unix(), 10)}, "created[lte]": {strconv.FormatInt(latest.Unix(), 10)}}
	var candidate provider.PaymentSnapshot
	seen := make(map[string]bool)
	for range 10 {
		var page struct {
			Object  string
			Data    []paymentObject
			HasMore bool `json:"has_more"`
		}
		if err := s.request(ctx, http.MethodGet, "/v1/payment_intents?"+query.Encode(), "", nil, &page); err != nil {
			return provider.PaymentSnapshot{}, false, err
		}
		if page.Object != "list" || (page.HasMore && len(page.Data) == 0) {
			return provider.PaymentSnapshot{}, false, fmt.Errorf("incomplete PaymentIntent list response")
		}
		for _, item := range page.Data {
			if seen[item.ID] || !paymentIDPattern.MatchString(item.ID) || item.Live == nil || *item.Live || item.Created < earliest.Unix() || item.Created > latest.Unix() {
				return provider.PaymentSnapshot{}, false, fmt.Errorf("invalid PaymentIntent in checkout readback")
			}
			seen[item.ID] = true
			if item.Metadata["intentguard_request"] != marker {
				continue
			}
			if candidate.ProviderID != "" {
				return provider.PaymentSnapshot{}, false, ErrConflictingCheckoutMarkers
			}
			var err error
			candidate, err = item.snapshot()
			if err != nil {
				return provider.PaymentSnapshot{}, false, err
			}
		}
		if !page.HasMore {
			return candidate, candidate.ProviderID != "", nil
		}
		query.Set("starting_after", page.Data[len(page.Data)-1].ID)
	}
	return provider.PaymentSnapshot{}, false, fmt.Errorf("checkout readback pagination limit reached")
}

func (s SandboxCheckout) RetrievePaymentWithRequestKey(ctx context.Context, id, key string) (provider.PaymentSnapshot, error) {
	if !paymentIDPattern.MatchString(id) || key == "" {
		return provider.PaymentSnapshot{}, fmt.Errorf("invalid checkout readback identity")
	}
	var item paymentObject
	if err := s.request(ctx, http.MethodGet, "/v1/payment_intents/"+id, "", nil, &item); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if item.ID != id {
		return provider.PaymentSnapshot{}, fmt.Errorf("individual PaymentIntent readback returned a different object")
	}
	snapshot, err := item.snapshot()
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if item.Metadata["intentguard_request"] != requestMarker(key) {
		return provider.PaymentSnapshot{}, ErrCheckoutMarkerMismatch
	}
	return snapshot, nil
}

// AuthenticatedAccount retrieves the direct account for the same sandbox key
// used by the payment adapter.
func (s SandboxCheckout) AuthenticatedAccount(ctx context.Context) (string, error) {
	var result struct {
		ID     string
		Object string
	}
	if err := s.request(ctx, http.MethodGet, "/v1/account", "", nil, &result); err != nil {
		return "", err
	}
	if result.Object != "account" || !accountIDPattern.MatchString(result.ID) {
		return "", fmt.Errorf("invalid authenticated Stripe account")
	}
	return result.ID, nil
}

// CaptureTestPayment requests one final capture, potentially smaller than the
// authorized amount. Sandbox-only credentials are enforced by the constructor.
func (s SandboxCheckout) CaptureTestPayment(ctx context.Context, id, key string, amount int64) (provider.PaymentSnapshot, error) {
	if !paymentIDPattern.MatchString(id) || key == "" || amount <= 0 {
		return provider.PaymentSnapshot{}, fmt.Errorf("invalid sandbox capture")
	}
	authorization, err := s.captureAuthorization(ctx, id, amount)
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	provider.ObserveCaptureAuthorization(ctx, authorization)
	ctx, cancel := context.WithDeadline(ctx, authorization.CaptureBefore)
	defer cancel()
	var captured paymentObject
	form := url.Values{"amount_to_capture": {strconv.FormatInt(amount, 10)}}
	if err := s.request(ctx, http.MethodPost, "/v1/payment_intents/"+id+"/capture", key, form, &captured); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if captured.ID != id || (captured.Status == "succeeded" && captured.AmountReceived != amount) {
		return provider.PaymentSnapshot{}, fmt.Errorf("unexpected sandbox capture response")
	}
	return captured.snapshot()
}

func (s SandboxCheckout) captureAuthorization(ctx context.Context, id string, amount int64) (provider.CaptureAuthorization, error) {
	var authorization struct {
		paymentObject
		AmountCapturable int64 `json:"amount_capturable"`
		Charge           struct {
			ID            string `json:"id"`
			Live          *bool  `json:"livemode"`
			PaymentIntent string `json:"payment_intent"`
			Currency      string `json:"currency"`
			Captured      *bool  `json:"captured"`
			Details       struct {
				Type string `json:"type"`
				Card struct {
					CaptureBefore int64 `json:"capture_before"`
				} `json:"card"`
			} `json:"payment_method_details"`
		} `json:"latest_charge"`
	}
	query := url.Values{"expand[]": {"latest_charge"}}
	if err := s.request(ctx, http.MethodGet, "/v1/payment_intents/"+id+"?"+query.Encode(), "", nil, &authorization); err != nil {
		return provider.CaptureAuthorization{}, err
	}
	payment, err := authorization.snapshot()
	charge := authorization.Charge
	if err != nil || payment.ProviderID != id || payment.Status != "requires_capture" || payment.CaptureMethod != "manual" ||
		payment.CapturedMinor != 0 || amount > authorization.AmountCapturable || amount > payment.AmountMinor ||
		!chargeIDPattern.MatchString(charge.ID) || charge.Live == nil || *charge.Live || charge.PaymentIntent != id ||
		charge.Currency != payment.Currency || charge.Captured == nil || *charge.Captured || charge.Details.Type != "card" ||
		charge.Details.Card.CaptureBefore <= 0 {
		return provider.CaptureAuthorization{}, fmt.Errorf("capture does not match an authenticated card authorization")
	}
	deadline := time.Unix(charge.Details.Card.CaptureBefore, 0)
	observed := time.Now()
	if !observed.Before(deadline) {
		return provider.CaptureAuthorization{}, context.DeadlineExceeded
	}
	return provider.CaptureAuthorization{
		PaymentID: id, ChargeID: charge.ID, Currency: charge.Currency, CapturableMinor: authorization.AmountCapturable,
		ObservedAt: observed.UTC(), CaptureBefore: deadline.UTC(),
	}, nil
}

// ConfirmTestDisputeCard uses Stripe's predefined test payment method that can
// produce a dispute after capture.
func (s SandboxCheckout) ConfirmTestDisputeCard(ctx context.Context, id, key string) (provider.PaymentSnapshot, error) {
	return s.confirmTestMethod(ctx, id, key, "pm_card_createDispute")
}

func (s SandboxCheckout) CancelTestPayment(ctx context.Context, id, key string) (provider.PaymentSnapshot, error) {
	if !paymentIDPattern.MatchString(id) || key == "" {
		return provider.PaymentSnapshot{}, fmt.Errorf("invalid sandbox cancellation")
	}
	var object paymentObject
	if err := s.request(ctx, http.MethodPost, "/v1/payment_intents/"+id+"/cancel", key, nil, &object); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if object.ID != id || object.Status != "canceled" {
		return provider.PaymentSnapshot{}, fmt.Errorf("unexpected sandbox cancellation response")
	}
	return object.snapshot()
}
