package stripe

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"intentguard.ai/internal/provider"
)

// RetrieveChargeSettlement observes the capture balance and every refund for
// the charge. It only reads Stripe and leaves pending balances visible.
func (s *SandboxProvider) RetrieveChargeSettlement(ctx context.Context, paymentID string, charge provider.CapturedCharge) (provider.ChargeSettlement, error) {
	var result provider.ChargeSettlement
	if !paymentIDPattern.MatchString(paymentID) || !chargeIDPattern.MatchString(charge.ID) {
		return result, fmt.Errorf("invalid settlement binding")
	}
	var err error
	result.Capture, err = s.retrieveSettlementBalance(ctx, charge.BalanceID, charge.ID, charge.Currency, charge.CapturedMinor)
	if err != nil {
		return result, err
	}
	params := url.Values{"charge": {charge.ID}, "limit": {"100"}}
	seen := make(map[string]bool)
	for {
		var page struct {
			Object  string
			HasMore bool `json:"has_more"`
			Data    []struct {
				ID, Object, Charge, Currency, Status string
				PaymentID                            string `json:"payment_intent"`
				BalanceID                            string `json:"balance_transaction"`
				FailureBalanceID                     string `json:"failure_balance_transaction"`
				Amount                               int64
			}
		}
		if err := s.request(ctx, http.MethodGet, "/v1/refunds?"+params.Encode(), "", nil, &page); err != nil {
			return result, err
		}
		if page.Object != "list" || (page.HasMore && len(page.Data) == 0) {
			return result, fmt.Errorf("invalid Stripe refund page")
		}
		for _, refund := range page.Data {
			if !refundIDPattern.MatchString(refund.ID) || seen[refund.ID] || refund.Object != "refund" || refund.Charge != charge.ID ||
				refund.PaymentID != paymentID || refund.Currency != charge.Currency || refund.Amount <= 0 {
				return result, fmt.Errorf("Stripe refund does not match captured charge")
			}
			observed := provider.SettlementRefund{ID: refund.ID, Status: refund.Status, Amount: refund.Amount}
			if refund.Status == "succeeded" || refund.BalanceID != "" {
				balance, err := s.retrieveSettlementBalance(ctx, refund.BalanceID, refund.ID, refund.Currency, -refund.Amount)
				if err != nil {
					return result, err
				}
				observed.Balance = &balance
			}
			if refund.FailureBalanceID != "" {
				balance, err := s.retrieveSettlementBalance(ctx, refund.FailureBalanceID, refund.ID, refund.Currency, refund.Amount)
				if err != nil {
					return result, err
				}
				observed.FailureBalance = &balance
			}
			result.Refunds = append(result.Refunds, observed)
			seen[refund.ID] = true
		}
		if !page.HasMore {
			break
		}
		params.Set("starting_after", page.Data[len(page.Data)-1].ID)
	}
	// Refunds can change while their pages are read. Do not promote a
	// settlement assembled across different generations of the charge.
	current, err := s.RetrieveCapturedCharge(ctx, paymentID)
	if err != nil {
		return provider.ChargeSettlement{}, err
	}
	if current != charge {
		return provider.ChargeSettlement{}, fmt.Errorf("Stripe charge changed during settlement readback")
	}
	return result, nil
}

func (s *SandboxProvider) retrieveSettlementBalance(ctx context.Context, id, source, currency string, amount int64) (provider.SettlementBalance, error) {
	var result provider.SettlementBalance
	if !balanceIDPattern.MatchString(id) {
		return result, fmt.Errorf("Stripe settlement balance is missing")
	}
	if err := s.request(ctx, http.MethodGet, "/v1/balance_transactions/"+id, "", nil, &result); err != nil {
		return result, err
	}
	if result.ID != id || result.Object != "balance_transaction" || result.Source != source || result.Currency != currency ||
		result.Amount != amount || result.Category == "" || (result.Status != "pending" && result.Status != "available") {
		return result, fmt.Errorf("Stripe settlement balance does not match its source")
	}
	if (result.Fee == nil) != (result.Net == nil) || (result.Fee != nil && result.Amount-*result.Fee != *result.Net) {
		return result, fmt.Errorf("Stripe balance transaction has inconsistent fee and net amounts")
	}
	return result, nil
}
