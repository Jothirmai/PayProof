package stripe

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"intentguard.ai/internal/provider"
)

var accountIDPattern = regexp.MustCompile(`^acct_[A-Za-z0-9]+$`)

type WebhookVerifier struct {
	secret        string
	directAccount string
	tolerance     time.Duration
}

func NewWebhookVerifier(secret string, tolerance time.Duration) (*WebhookVerifier, error) {
	if !strings.HasPrefix(secret, "whsec_") || len(secret) == len("whsec_") || tolerance <= 0 {
		return nil, errors.New("a webhook signing secret and positive tolerance are required")
	}
	return &WebhookVerifier{secret: secret, tolerance: tolerance}, nil
}

// WithDirectAccount binds a dedicated direct-account endpoint's signing
// secret to its trusted deployment account. Use a separate unbound verifier
// for a Connect endpoint that receives signed account identifiers.
func (v *WebhookVerifier) WithDirectAccount(account string) (*WebhookVerifier, error) {
	if account != "" && !accountIDPattern.MatchString(account) {
		return nil, errors.New("invalid direct Stripe account ID")
	}
	copy := *v
	copy.directAccount = account
	return &copy, nil
}

func (v *WebhookVerifier) VerifyAndDecodeWebhook(raw []byte, signature string) (provider.ProviderEvent, error) {
	return v.verifyAt(raw, signature, time.Now().UTC())
}

// VerifyRetainedWebhook verifies encrypted receipt evidence against its original
// trusted receive time. It is for offline replay, never network ingress.
func (v *WebhookVerifier) VerifyRetainedWebhook(raw []byte, signature string, received time.Time) (provider.ProviderEvent, error) {
	if received.IsZero() || received.After(time.Now().UTC()) {
		return provider.ProviderEvent{}, errors.New("invalid retained webhook receipt time")
	}
	return v.verifyAt(raw, signature, received)
}

func (v *WebhookVerifier) verifyAt(raw []byte, signature string, now time.Time) (provider.ProviderEvent, error) {
	timestamp := ""
	var signatures [][]byte
	for _, item := range strings.Split(signature, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(item), "=")
		switch key {
		case "t":
			if timestamp != "" {
				return provider.ProviderEvent{}, errors.New("duplicate signature timestamp")
			}
			timestamp = value
		case "v1":
			decoded, err := hex.DecodeString(value)
			if err == nil && len(decoded) == sha256.Size {
				signatures = append(signatures, decoded)
			}
		}
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || seconds <= 0 {
		return provider.ProviderEvent{}, errors.New("invalid signature timestamp")
	}
	signedAt := time.Unix(seconds, 0)
	if signedAt.Before(now.Add(-v.tolerance)) || signedAt.After(now.Add(v.tolerance)) {
		return provider.ProviderEvent{}, errors.New("signature timestamp outside tolerance")
	}
	mac := hmac.New(sha256.New, []byte(v.secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(raw)
	digest := mac.Sum(nil)
	valid := false
	for _, candidate := range signatures {
		valid = hmac.Equal(candidate, digest) || valid
	}
	if !valid {
		return provider.ProviderEvent{}, errors.New("invalid webhook signature")
	}

	var payload struct {
		ID      string `json:"id"`
		Account string `json:"account"`
		Object  string `json:"object"`
		Type    string `json:"type"`
		Live    *bool  `json:"livemode"`
		Created int64  `json:"created"`
		Version string `json:"api_version"`
		Data    struct {
			Object struct {
				ID             string `json:"id"`
				Kind           string `json:"object"`
				Charge         string `json:"charge"`
				LatestCharge   string `json:"latest_charge"`
				PaymentIntent  string `json:"payment_intent"`
				Status         string `json:"status"`
				Amount         int64  `json:"amount"`
				AmountReceived int64  `json:"amount_received"`
				Currency       string `json:"currency"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil ||
		payload.Object != "event" || payload.ID == "" || payload.Type == "" ||
		payload.Live == nil || *payload.Live || payload.Created <= 0 || payload.Data.Object.ID == "" {
		return provider.ProviderEvent{}, errors.New("expected a Stripe test-mode snapshot event")
	}
	account := payload.Account
	if v.directAccount != "" && account != "" && account != v.directAccount {
		return provider.ProviderEvent{}, errors.New("signed Stripe account conflicts with the direct endpoint binding")
	}
	if account == "" {
		account = v.directAccount
	}
	if account != "" && !accountIDPattern.MatchString(account) {
		return provider.ProviderEvent{}, errors.New("invalid signed Stripe account ID")
	}
	object := payload.Data.Object
	chargeID := object.Charge
	paymentID := object.PaymentIntent
	if object.Kind == "payment_intent" {
		paymentID = object.ID
		chargeID = object.LatestCharge
	}
	if payload.Type == "payment_intent.succeeded" &&
		(object.Kind != "payment_intent" || object.Status != "succeeded" || object.AmountReceived <= 0 || !currencyPattern.MatchString(object.Currency)) {
		return provider.ProviderEvent{}, errors.New("invalid succeeded PaymentIntent snapshot")
	}
	switch payload.Type {
	case "payment_intent.created", "payment_intent.canceled", "payment_intent.payment_failed", "payment_intent.processing":
		if object.Kind != "payment_intent" || !paymentIDPattern.MatchString(object.ID) {
			return provider.ProviderEvent{}, errors.New("invalid PaymentIntent lifecycle snapshot")
		}
	case "refund.created", "refund.updated", "refund.failed":
		if object.Kind != "refund" || !refundIDPattern.MatchString(object.ID) || !paymentIDPattern.MatchString(paymentID) ||
			!chargeIDPattern.MatchString(chargeID) || object.Amount <= 0 || !currencyPattern.MatchString(object.Currency) {
			return provider.ProviderEvent{}, errors.New("invalid refund snapshot for a captured charge")
		}
	case "charge.dispute.created", "charge.dispute.updated", "charge.dispute.closed", "charge.dispute.funds_withdrawn", "charge.dispute.funds_reinstated":
		if object.Kind != "dispute" || !disputeIDPattern.MatchString(object.ID) || !paymentIDPattern.MatchString(paymentID) ||
			!chargeIDPattern.MatchString(chargeID) || object.Amount <= 0 || !currencyPattern.MatchString(object.Currency) {
			return provider.ProviderEvent{}, errors.New("invalid dispute snapshot for a captured charge")
		}
	}
	// pending_webhooks is a delivery counter. Every other signed field,
	// including the complete event data and API version, remains bound.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var signedSnapshot map[string]any
	if err := decoder.Decode(&signedSnapshot); err != nil {
		return provider.ProviderEvent{}, err
	}
	delete(signedSnapshot, "pending_webhooks")
	canonical, err := json.Marshal(signedSnapshot)
	if err != nil {
		return provider.ProviderEvent{}, err
	}
	return provider.ProviderEvent{
		EventID: payload.ID, AccountID: account, ChargeID: chargeID, Type: payload.Type, ProviderID: object.ID, PaymentID: paymentID,
		PaymentStatus: object.Status, AmountReceivedMinor: object.AmountReceived, ObjectAmountMinor: object.Amount, Currency: object.Currency,
		OccurredAt: time.Unix(payload.Created, 0).UTC(), ReceivedAt: now, Origin: "stripe_sandbox",
		PayloadDigest: sha256Sum(raw), SnapshotDigest: sha256Sum(canonical), PayloadRedacted: []byte("redacted"), VerifiedSignature: true,
		APIVersion: payload.Version, TestMode: true,
	}, nil
}
