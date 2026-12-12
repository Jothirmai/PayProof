package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"intentguard.ai/internal/provider"
)

const sandboxAPIVersion = "2024-06-20"

var paymentIDPattern = regexp.MustCompile(`^pi_[A-Za-z0-9_]+$`)
var currencyPattern = regexp.MustCompile(`^[a-z]{3}$`)

// SandboxProvider uses Stripe's fixed API origin with a test secret.
type SandboxProvider struct {
	key    string
	client *http.Client
	*WebhookVerifier
}

func NewSandboxProvider(key, webhookSecret string) (*SandboxProvider, error) {
	if !strings.HasPrefix(key, "sk_test_") || len(key) == len("sk_test_") {
		return nil, fmt.Errorf("Stripe test secret key required")
	}
	verifier, err := NewWebhookVerifier(webhookSecret, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	return &SandboxProvider{key: key, WebhookVerifier: verifier, client: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// WithTransport returns a sandbox client with the same credentials and HTTP
// policy, using a decorated version of its existing transport.
func (s *SandboxProvider) WithTransport(wrap func(http.RoundTripper) http.RoundTripper) *SandboxProvider {
	copy := *s
	client := *s.client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = wrap(base)
	copy.client = &client
	return &copy
}

type paymentObject struct {
	ID             string            `json:"id"`
	Live           *bool             `json:"livemode"`
	Status         string            `json:"status"`
	Amount         int64             `json:"amount"`
	Currency       string            `json:"currency"`
	Created        int64             `json:"created"`
	LatestCharge   string            `json:"latest_charge"`
	CaptureMethod  string            `json:"capture_method"`
	AmountReceived int64             `json:"amount_received"`
	Metadata       map[string]string `json:"metadata"`
}

func (s *SandboxProvider) CreatePayment(ctx context.Context, r provider.CreatePaymentRequest) (provider.PaymentSnapshot, error) {
	if r.AmountMinor <= 0 || !currencyPattern.MatchString(r.Currency) || r.IdempotencyKey == "" {
		return provider.PaymentSnapshot{}, fmt.Errorf("valid amount, currency and idempotency key required")
	}
	form := url.Values{
		"amount": {strconv.FormatInt(r.AmountMinor, 10)}, "currency": {r.Currency},
	}
	return s.create(ctx, r, form)
}

func (s *SandboxProvider) create(ctx context.Context, r provider.CreatePaymentRequest, form url.Values) (provider.PaymentSnapshot, error) {
	var result paymentObject
	if err := s.request(ctx, http.MethodPost, "/v1/payment_intents", r.IdempotencyKey, form, &result); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	return result.snapshot()
}

func (s *SandboxProvider) RetrievePayment(ctx context.Context, id string) (provider.PaymentSnapshot, error) {
	if !paymentIDPattern.MatchString(id) {
		return provider.PaymentSnapshot{}, fmt.Errorf("invalid PaymentIntent ID")
	}
	var result paymentObject
	if err := s.request(ctx, http.MethodGet, "/v1/payment_intents/"+id, "", nil, &result); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	return result.snapshot()
}

func (p paymentObject) snapshot() (provider.PaymentSnapshot, error) {
	if p.Live == nil || *p.Live || !paymentIDPattern.MatchString(p.ID) || p.Status == "" ||
		p.Amount <= 0 || !currencyPattern.MatchString(p.Currency) || p.Created <= 0 {
		return provider.PaymentSnapshot{}, fmt.Errorf("unexpected test PaymentIntent response")
	}
	return provider.PaymentSnapshot{ProviderID: p.ID, Status: p.Status, AmountMinor: p.Amount,
		Currency: p.Currency, CapturedMinor: p.AmountReceived, CaptureMethod: p.CaptureMethod, CreatedAt: time.Unix(p.Created, 0).UTC()}, nil
}

func (s *SandboxProvider) request(ctx context.Context, method, path, key string, form url.Values, target any) error {
	_, err := s.requestWithStatus(ctx, method, path, key, form, target)
	return err
}

func (s *SandboxProvider) requestWithStatus(ctx context.Context, method, path, key string, form url.Values, target any) (int, error) {
	if method == http.MethodPost {
		ctx = provider.TraceMutationWrite(ctx)
	}
	encoded := form.Encode()
	req, err := http.NewRequestWithContext(ctx, method, "https://api.stripe.com"+path, strings.NewReader(encoded))
	if err != nil {
		return 0, err
	}
	req.SetBasicAuth(s.key, "")
	req.Header.Set("Stripe-Version", sandboxAPIVersion)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Idempotency-Key", key)
		// Retry mutations through managed dispatch so each send has a fresh expiry gate.
		req.GetBody = nil
		if err := provider.CheckMutationRequest(ctx, provider.MutationRequest{
			Method: req.Method, URL: req.URL.String(), IdempotencyKey: req.Header.Get("Idempotency-Key"), Form: encoded,
		}); err != nil {
			return 0, err
		}
		if err := provider.CheckMutationGate(ctx); err != nil {
			return 0, err
		}
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if method == http.MethodPost {
		requestID := resp.Header.Get("Request-Id")
		if stripeRequestIDPattern.MatchString(requestID) {
			slog.Info("Stripe test mutation response", "http_status", resp.StatusCode, "stripe_request_id", requestID)
		}
	}
	const maxBody = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return resp.StatusCode, err
	}
	if len(data) > maxBody {
		return resp.StatusCode, fmt.Errorf("Stripe response exceeded size limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &body)
		code := ""
		if stripeErrorCodePattern.MatchString(body.Error.Code) {
			code = body.Error.Code
		}
		return resp.StatusCode, &HTTPStatusError{StatusCode: resp.StatusCode, Code: code}
	}
	if err := json.Unmarshal(data, target); err != nil {
		return resp.StatusCode, fmt.Errorf("invalid Stripe response")
	}
	return resp.StatusCode, nil
}

var _ provider.PaymentProvider = (*SandboxProvider)(nil)

// ConfirmTestVisa confirms a sandbox intent with Stripe's fixed test Visa method.
func (s *SandboxProvider) ConfirmTestVisa(ctx context.Context, id, key string) (provider.PaymentSnapshot, error) {
	return s.confirmTestMethod(ctx, id, key, "pm_card_visa")
}

// ConfirmTestDecline submits Stripe's fixed generic-decline test method.
func (s *SandboxProvider) ConfirmTestDecline(ctx context.Context, id, key string) (provider.PaymentSnapshot, error) {
	return s.confirmTestMethod(ctx, id, key, "pm_card_visa_chargeDeclined")
}

func (s *SandboxProvider) confirmTestMethod(ctx context.Context, id, key, method string) (provider.PaymentSnapshot, error) {
	if !paymentIDPattern.MatchString(id) || key == "" {
		return provider.PaymentSnapshot{}, fmt.Errorf("valid PaymentIntent ID and confirmation idempotency key required")
	}
	form := url.Values{
		"payment_method": {method},
		"return_url":     {"http://127.0.0.1:8090/"},
	}
	var result paymentObject
	if err := s.request(ctx, http.MethodPost, "/v1/payment_intents/"+id+"/confirm", key, form, &result); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	snapshot, err := result.snapshot()
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if snapshot.ProviderID != id {
		return provider.PaymentSnapshot{}, fmt.Errorf("confirmation returned a different PaymentIntent")
	}
	return snapshot, nil
}

// HTTPStatusError reports Stripe's status without including the response body.
type HTTPStatusError struct {
	StatusCode int
	Code       string
}

var stripeErrorCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
var stripeRequestIDPattern = regexp.MustCompile(`^req_[A-Za-z0-9]{1,64}$`)

func (e *HTTPStatusError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("Stripe returned HTTP %d (%s)", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("Stripe returned HTTP %d", e.StatusCode)
}
