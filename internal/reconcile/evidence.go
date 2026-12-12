package reconcile

import (
	"fmt"
	"math"
	"time"
)

// Evidence is one purchase snapshot assembled by a trusted operator or collector.
type Evidence struct {
	PurchaseID string            `json:"purchase_id"`
	AsOf       time.Time         `json:"as_of"`
	Approval   *ApprovalEvidence `json:"approval"`
	Provider   *ProviderEvidence `json:"provider"`
	Ledger     *LedgerEvidence   `json:"ledger"`
	Delivery   *DeliveryEvidence `json:"delivery"`
	Usage      []UsageEvidence   `json:"usage,omitempty"`
}

type UsageEvidence struct {
	RequestID string `json:"request_id"`
	Billed    *int64 `json:"billed,omitempty"`
	Metered   *int64 `json:"metered,omitempty"`
}

type ApprovalEvidence struct {
	MaxTotal           int64  `json:"max_total"`
	Currency           string `json:"currency"`
	SingleUse          bool   `json:"single_use"`
	ExpectedUnits      int64  `json:"expected_units"`
	RevokeOnFullRefund bool   `json:"revoke_on_full_refund"`
}

type ProviderEvidence struct {
	Charges     []Charge `json:"charges"`
	State       string   `json:"state"`
	Refunded    *int64   `json:"refunded"`
	BilledUnits *int64   `json:"billed_units"`
	Disputed    bool     `json:"disputed"`
}

type Charge struct {
	ID       string `json:"id"`
	OrderID  string `json:"order_id"`
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
}

type LedgerEvidence struct {
	OrderID  string    `json:"order_id"`
	Currency string    `json:"currency"`
	Captured int64     `json:"captured"`
	Refunded *int64    `json:"refunded"`
	State    string    `json:"state"`
	Deadline time.Time `json:"deadline"`
}

type DeliveryEvidence struct {
	Units             int64     `json:"units"`
	MeteredUnits      *int64    `json:"metered_units"`
	EntitlementActive *bool     `json:"entitlement_active"`
	Deadline          time.Time `json:"deadline"`
}

// Evaluate reconciles a supplied snapshot without inferring missing evidence.
func Evaluate(e Evidence) (*Report, error) {
	if e.PurchaseID == "" || e.AsOf.IsZero() {
		return nil, fmt.Errorf("purchase_id and as_of are required")
	}
	a, p, l, d := e.Approval, e.Provider, e.Ledger, e.Delivery
	r := &Report{PurchaseID: e.PurchaseID}
	statuses := [10]FindingStatus{}
	for i := range statuses {
		statuses[i] = StatusNeedsReview
	}
	if a != nil {
		if a.MaxTotal <= 0 || a.ExpectedUnits < 0 || a.Currency == "" {
			return nil, fmt.Errorf("invalid approval evidence")
		}
		r.Authorized = a.MaxTotal
	}
	if l != nil {
		if l.Captured < 0 || negative(l.Refunded) || l.Currency == "" {
			return nil, fmt.Errorf("invalid ledger evidence")
		}
		r.Ledgered = l.Captured
	}
	if d != nil {
		if d.Units < 0 || negative(d.MeteredUnits) {
			return nil, fmt.Errorf("invalid delivery evidence")
		}
		r.Delivered = d.Units
	}
	if p != nil {
		if negative(p.Refunded) || negative(p.BilledUnits) {
			return nil, fmt.Errorf("invalid provider evidence")
		}
		seen := make(map[string]bool)
		currency, mapped := true, l != nil && l.OrderID != ""
		for _, c := range p.Charges {
			if c.ID == "" || seen[c.ID] || c.Currency == "" || c.Amount <= 0 || c.Amount > math.MaxInt64-r.Confirmed {
				return nil, fmt.Errorf("invalid or duplicate captured charge")
			}
			seen[c.ID] = true
			r.Confirmed += c.Amount
			currency = currency && a != nil && c.Currency == a.Currency
			mapped = mapped && c.OrderID == l.OrderID
		}
		if a != nil {
			statuses[1] = match(!a.SingleUse || len(p.Charges) <= 1)
			if currency {
				statuses[0] = match(r.Confirmed <= a.MaxTotal)
			}
		}
		if a != nil && l != nil {
			statuses[7] = match(currency && l.Currency == a.Currency)
			statuses[8] = match(len(p.Charges) == 0 || mapped)
			if statuses[7] == StatusMatched {
				statuses[2] = compareAt(e.AsOf, l.Deadline, r.Confirmed == l.Captured)
				if p.Refunded != nil && l.Refunded != nil {
					statuses[4] = compareAt(e.AsOf, l.Deadline, *p.Refunded == *l.Refunded)
				}
			}
			if p.State != "" && l.State != "" {
				switch p.State {
				case "processing":
					statuses[9] = compareAt(e.AsOf, l.Deadline, false)
				case "succeeded", "failed", "canceled", "refunded":
					statuses[9] = compareAt(e.AsOf, l.Deadline, p.State == l.State)
				default:
					statuses[9] = StatusUnsupported
				}
				if p.Disputed {
					statuses[9] = StatusDisputed
				}
			}
		} else if a == nil && len(p.Charges) > 0 {
			statuses[8] = StatusMismatch
		}
		if a != nil && d != nil {
			switch {
			case r.Confirmed > 0:
				statuses[3] = compareAt(e.AsOf, d.Deadline, d.Units >= a.ExpectedUnits)
			case p.State == "processing":
				statuses[3] = StatusPending
			case p.State == "failed" || p.State == "canceled":
				statuses[3] = StatusMatched
			}
			if p.Refunded != nil && d.EntitlementActive != nil {
				fullRefund := r.Confirmed > 0 && *p.Refunded >= r.Confirmed
				statuses[5] = match(!a.RevokeOnFullRefund || !fullRefund || !*d.EntitlementActive)
			}
		}
		if d != nil {
			if p.BilledUnits != nil && d.MeteredUnits != nil {
				statuses[6] = match(*p.BilledUnits == *d.MeteredUnits)
			} else {
				statuses[6] = StatusUnsupported
			}
		}
	}
	if len(e.Usage) > 0 {
		seen := make(map[string]bool, len(e.Usage))
		statuses[6] = StatusMatched
		for _, usage := range e.Usage {
			if usage.RequestID == "" || seen[usage.RequestID] || negative(usage.Billed) || negative(usage.Metered) {
				return nil, fmt.Errorf("invalid or duplicate service request evidence")
			}
			seen[usage.RequestID] = true
			if usage.Billed == nil || usage.Metered == nil {
				if statuses[6] == StatusMatched {
					statuses[6] = StatusNeedsReview
				}
			} else if *usage.Billed != *usage.Metered {
				statuses[6] = StatusMismatch
			}
		}
	}
	labels := [...]string{"Authorized spending", "Logical purchase uniqueness", "Ledger agreement", "Delivery completeness", "Refund agreement", "Entitlement consistency", "Usage billing agreement", "Currency integrity", "Unmatched transaction", "Terminal convergence"}
	refs := [...][]string{
		{"approval", "provider.charges"}, {"approval", "provider.charges"},
		{"provider.charges", "ledger"}, {"approval", "provider", "delivery"},
		{"provider.refunded", "ledger.refunded"}, {"approval", "provider.refunded", "delivery.entitlement_active"},
		{"provider.billed_units", "delivery.metered_units"}, {"approval", "provider.charges", "ledger"},
		{"approval", "provider.charges", "ledger.order_id"}, {"provider.state", "ledger.state"},
	}
	if len(e.Usage) > 0 {
		refs[6] = []string{"usage.request_id", "usage.billed", "usage.metered"}
	}
	for i, status := range statuses {
		r.Findings = append(r.Findings, Finding{
			RuleID: fmt.Sprintf("REC-%02d", i+1), Status: status,
			Explanation: labels[i], Evidence: map[string]interface{}{"paths": refs[i]},
		})
		switch status {
		case StatusPending, StatusNeedsReview, StatusUnsupported, StatusDisputed:
			r.Unresolved = true
		}
	}
	return r, nil
}

func negative(value *int64) bool {
	return value != nil && *value < 0
}

func match(ok bool) FindingStatus {
	if ok {
		return StatusMatched
	}
	return StatusMismatch
}

func compareAt(now, deadline time.Time, ok bool) FindingStatus {
	if ok {
		return StatusMatched
	}
	if deadline.IsZero() {
		return StatusNeedsReview
	}
	if now.Before(deadline) {
		return StatusPending
	}
	return StatusMismatch
}
