package stripe

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"intentguard.ai/internal/provider"
)

var disputeIDPattern = regexp.MustCompile(`^(du|dp)_[A-Za-z0-9_]+$`)
var balanceIDPattern = regexp.MustCompile(`^txn_[A-Za-z0-9_]+$`)

func SandboxAppealFields(stage string) (string, url.Values) {
	switch stage {
	case "initial":
		return "needs_response", url.Values{"evidence[uncategorized_text]": {"losing_evidence_for_appeal"}, "submit": {"true"}}
	case "final":
		return "appeal_needs_response", url.Values{"evidence[appeal][card][reason_for_filing]": {"winning_evidence"}, "submit": {"true"}}
	default:
		return "", nil
	}
}

func (s SandboxCheckout) SubmitSandboxAppeal(ctx context.Context, id, key, stage string) (string, error) {
	_, fields := SandboxAppealFields(stage)
	if !disputeIDPattern.MatchString(id) || key == "" || fields == nil {
		return "", fmt.Errorf("invalid test appeal request")
	}
	var response struct {
		ID, Object, Status string
		Live               *bool `json:"livemode"`
	}
	if err := s.request(ctx, http.MethodPost, "/v1/disputes/"+id, key, fields, &response); err != nil {
		return "", err
	}
	if response.ID != id || response.Object != "dispute" || response.Live == nil || *response.Live || response.Status == "" {
		return "", fmt.Errorf("unexpected test appeal response")
	}
	return response.Status, nil
}

// RetrieveDispute reads the dispute and each referenced balance entry from the
// authenticated account. Webhook order is not used as financial evidence.
func (s SandboxCheckout) RetrieveDispute(ctx context.Context, id string) (provider.DisputeSnapshot, error) {
	var snapshot provider.DisputeSnapshot
	if !disputeIDPattern.MatchString(id) {
		return snapshot, fmt.Errorf("invalid dispute ID")
	}
	var dispute struct {
		ID, Object, Charge, Currency, Status string
		PaymentIntent                        string `json:"payment_intent"`
		Amount                               int64
		EvidenceDetails                      struct {
			DueBy   int64 `json:"due_by"`
			PastDue bool  `json:"past_due"`
		} `json:"evidence_details"`
		Balances []struct{ ID string } `json:"balance_transactions"`
	}
	if err := s.request(ctx, http.MethodGet, "/v1/disputes/"+id, "", nil, &dispute); err != nil {
		return snapshot, err
	}
	if dispute.ID != id || dispute.Object != "dispute" || !paymentIDPattern.MatchString(dispute.PaymentIntent) ||
		!chargeIDPattern.MatchString(dispute.Charge) || !currencyPattern.MatchString(dispute.Currency) || dispute.Amount <= 0 {
		return snapshot, fmt.Errorf("dispute lacks supported PaymentIntent and charge evidence")
	}
	snapshot = provider.DisputeSnapshot{ID: id, PaymentID: dispute.PaymentIntent, ChargeID: dispute.Charge,
		Status: dispute.Status, Currency: dispute.Currency, AmountMinor: dispute.Amount}
	if dispute.EvidenceDetails.DueBy > 0 && !dispute.EvidenceDetails.PastDue {
		snapshot.EvidenceDueAt = time.Unix(dispute.EvidenceDetails.DueBy, 0).UTC()
	}
	seen := make(map[string]bool)
	for _, reference := range dispute.Balances {
		if !balanceIDPattern.MatchString(reference.ID) || seen[reference.ID] {
			return provider.DisputeSnapshot{}, fmt.Errorf("invalid dispute balance ID")
		}
		seen[reference.ID] = true
		var balance struct {
			ID, Object, Source, Currency, Status string
			Amount, Fee, Net                     int64
			Category                             string `json:"reporting_category"`
		}
		if err := s.request(ctx, http.MethodGet, "/v1/balance_transactions/"+reference.ID, "", nil, &balance); err != nil {
			return provider.DisputeSnapshot{}, err
		}
		if balance.ID != reference.ID || balance.Object != "balance_transaction" || !currencyPattern.MatchString(balance.Currency) ||
			balance.Category == "" || (balance.Source != id && balance.Source != dispute.Charge) ||
			(balance.Status != "pending" && balance.Status != "available") {
			return provider.DisputeSnapshot{}, fmt.Errorf("balance entry does not match the dispute")
		}
		snapshot.Entries = append(snapshot.Entries, provider.DisputeBalanceEntry{ID: balance.ID, SourceRef: balance.Source,
			Currency: balance.Currency, Category: balance.Category, Status: balance.Status,
			AmountMinor: balance.Amount, FeeMinor: balance.Fee, NetMinor: balance.Net})
	}
	return snapshot, nil
}
