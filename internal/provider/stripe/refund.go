package stripe

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"intentguard.ai/internal/provider"
)

var chargeIDPattern = regexp.MustCompile(`^ch_[A-Za-z0-9_]+$`)
var refundIDPattern = regexp.MustCompile(`^re_[A-Za-z0-9_]+$`)

type CapturedCharge = provider.CapturedCharge

func (s *SandboxProvider) RetrieveCapturedCharge(ctx context.Context, id string) (CapturedCharge, error) {
	if !paymentIDPattern.MatchString(id) {
		return CapturedCharge{}, fmt.Errorf("invalid PaymentIntent ID")
	}
	var payment paymentObject
	if err := s.request(ctx, http.MethodGet, "/v1/payment_intents/"+id, "", nil, &payment); err != nil {
		return CapturedCharge{}, err
	}
	if _, err := payment.snapshot(); err != nil {
		return CapturedCharge{}, err
	}
	if payment.ID != id || payment.Status != "succeeded" || payment.AmountReceived <= 0 ||
		!chargeIDPattern.MatchString(payment.LatestCharge) {
		return CapturedCharge{}, fmt.Errorf("PaymentIntent has no verified successful sandbox capture")
	}
	var charge struct {
		ID             string `json:"id"`
		Live           *bool  `json:"livemode"`
		PaymentIntent  string `json:"payment_intent"`
		Status         string `json:"status"`
		Captured       bool   `json:"captured"`
		AmountCaptured int64  `json:"amount_captured"`
		AmountRefunded int64  `json:"amount_refunded"`
		Currency       string `json:"currency"`
		BalanceID      string `json:"balance_transaction"`
	}
	if err := s.request(ctx, http.MethodGet, "/v1/charges/"+payment.LatestCharge, "", nil, &charge); err != nil {
		return CapturedCharge{}, err
	}
	if charge.ID != payment.LatestCharge || charge.Live == nil || *charge.Live || charge.PaymentIntent != id ||
		charge.Status != "succeeded" || !charge.Captured || charge.AmountCaptured != payment.AmountReceived ||
		charge.Currency != payment.Currency || charge.AmountRefunded < 0 || charge.AmountRefunded > payment.Amount {
		return CapturedCharge{}, fmt.Errorf("charge does not match the captured sandbox PaymentIntent")
	}
	return CapturedCharge{ID: charge.ID, PaymentStatus: payment.Status, Currency: charge.Currency, BalanceID: charge.BalanceID,
		CapturedMinor: charge.AmountCaptured, RefundedMinor: charge.AmountRefunded}, nil
}

func (s SandboxCheckout) RetrieveRefundBalance(ctx context.Context, id string) (provider.RefundBalanceEvidence, error) {
	var evidence provider.RefundBalanceEvidence
	if !refundIDPattern.MatchString(id) {
		return evidence, fmt.Errorf("invalid refund ID")
	}
	var refund struct {
		ID, Object, Charge, Currency, Status string
		Live                                 *bool  `json:"livemode"`
		PaymentID                            string `json:"payment_intent"`
		BalanceID                            string `json:"balance_transaction"`
		Amount                               int64
	}
	if err := s.request(ctx, http.MethodGet, "/v1/refunds/"+id, "", nil, &refund); err != nil {
		return evidence, err
	}
	if refund.ID != id || refund.Object != "refund" || refund.Status != "succeeded" || (refund.Live != nil && *refund.Live) || refund.Amount <= 0 ||
		!balanceIDPattern.MatchString(refund.BalanceID) || !chargeIDPattern.MatchString(refund.Charge) || !paymentIDPattern.MatchString(refund.PaymentID) || !currencyPattern.MatchString(refund.Currency) {
		return evidence, fmt.Errorf("successful refund balance evidence unavailable")
	}
	var balance struct {
		ID, Object, Source, Currency string
		Category                     string `json:"reporting_category"`
		Amount                       int64
	}
	if err := s.request(ctx, http.MethodGet, "/v1/balance_transactions/"+refund.BalanceID, "", nil, &balance); err != nil {
		return evidence, err
	}
	if balance.ID != refund.BalanceID || balance.Object != "balance_transaction" || balance.Source != id || balance.Currency != refund.Currency || balance.Amount != -refund.Amount || balance.Category == "" {
		return evidence, fmt.Errorf("refund balance transaction does not match refund")
	}
	return provider.RefundBalanceEvidence{RefundID: id, PaymentID: refund.PaymentID, ChargeID: refund.Charge, Currency: refund.Currency, BalanceID: balance.ID, Category: balance.Category, AmountMinor: refund.Amount}, nil
}

// RetrieveRefundFailure observes an individual refund and any offsetting balances.
func (s SandboxCheckout) RetrieveRefundFailure(ctx context.Context, id string) (provider.RefundFailureEvidence, error) {
	var evidence provider.RefundFailureEvidence
	if !refundIDPattern.MatchString(id) {
		return evidence, fmt.Errorf("invalid refund ID")
	}
	var refund struct {
		ID, Object, Charge, Currency, Status string
		Live                                 *bool  `json:"livemode"`
		PaymentID                            string `json:"payment_intent"`
		DebitID                              string `json:"balance_transaction"`
		CreditID                             string `json:"failure_balance_transaction"`
		Amount                               int64
	}
	if err := s.request(ctx, http.MethodGet, "/v1/refunds/"+id, "", nil, &refund); err != nil {
		return evidence, err
	}
	if refund.ID != id || refund.Object != "refund" || (refund.Live != nil && *refund.Live) || refund.Amount <= 0 ||
		!chargeIDPattern.MatchString(refund.Charge) || !paymentIDPattern.MatchString(refund.PaymentID) || !currencyPattern.MatchString(refund.Currency) {
		return evidence, fmt.Errorf("unexpected refund response")
	}
	evidence = provider.RefundFailureEvidence{RefundID: id, PaymentID: refund.PaymentID, ChargeID: refund.Charge, Currency: refund.Currency, Status: refund.Status, AmountMinor: refund.Amount}
	if refund.Status != "failed" {
		return evidence, nil
	}
	if refund.DebitID != "" {
		balance, err := s.retrieveSettlementBalance(ctx, refund.DebitID, id, refund.Currency, -refund.Amount)
		if err != nil {
			return evidence, err
		}
		evidence.Debit = &balance
	}
	if refund.CreditID != "" {
		balance, err := s.retrieveSettlementBalance(ctx, refund.CreditID, id, refund.Currency, refund.Amount)
		if err != nil {
			return evidence, err
		}
		evidence.Credit = &balance
	}
	return evidence, nil
}

func (s *SandboxProvider) Refund(ctx context.Context, r provider.RefundRequest) (provider.RefundSnapshot, error) {
	if !paymentIDPattern.MatchString(r.PaymentID) || r.AmountMinor <= 0 || r.IdempotencyKey == "" {
		return provider.RefundSnapshot{}, fmt.Errorf("valid payment ID, explicit refund amount and idempotency key required")
	}
	captured, err := s.RetrieveCapturedCharge(ctx, r.PaymentID)
	if err != nil {
		return provider.RefundSnapshot{}, err
	}
	if r.AmountMinor > captured.CapturedMinor {
		return provider.RefundSnapshot{}, fmt.Errorf("refund exceeds captured amount")
	}
	// Stripe checks remaining balance. A locally exhausted balance can also
	// follow a successful prior request whose response was lost.
	form := url.Values{"payment_intent": {r.PaymentID}, "amount": {strconv.FormatInt(r.AmountMinor, 10)}}
	if r.Reason != "" {
		form.Set("reason", r.Reason)
	}
	var result struct {
		ID            string `json:"id"`
		Object        string `json:"object"`
		Live          *bool  `json:"livemode"`
		Charge        string `json:"charge"`
		PaymentIntent string `json:"payment_intent"`
		Amount        int64  `json:"amount"`
		Currency      string `json:"currency"`
		Status        string `json:"status"`
		Created       int64  `json:"created"`
	}
	httpStatus, err := s.requestWithStatus(ctx, http.MethodPost, "/v1/refunds", r.IdempotencyKey, form, &result)
	if err != nil {
		return provider.RefundSnapshot{}, fmt.Errorf("refund POST (HTTP %d, charge %s): %w", httpStatus, captured.ID, err)
	}
	if result.Object != "refund" || (result.Live != nil && *result.Live) || !refundIDPattern.MatchString(result.ID) ||
		result.Charge != captured.ID || result.PaymentIntent != r.PaymentID ||
		result.Amount != r.AmountMinor || result.Currency != captured.Currency || result.Created <= 0 {
		return provider.RefundSnapshot{}, fmt.Errorf("refund POST HTTP %d: response does not match sandbox charge %s", httpStatus, captured.ID)
	}
	switch result.Status {
	case "pending", "requires_action", "succeeded", "failed", "canceled":
	default:
		return provider.RefundSnapshot{}, fmt.Errorf("refund POST HTTP %d: unexpected status for refund %s", httpStatus, result.ID)
	}
	return provider.RefundSnapshot{RefundID: result.ID, ChargeID: result.Charge, HTTPStatus: httpStatus,
		AmountMinor: result.Amount, Currency: result.Currency, Status: result.Status, CreatedAt: time.Unix(result.Created, 0).UTC()}, nil
}
