package reconcile

import (
	"testing"
	"time"
)

func TestEvaluate(t *testing.T) {
	now := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	zero, refund, billed, metered := int64(0), int64(5000), int64(2), int64(1)
	active := true
	evidence := Evidence{
		PurchaseID: "purchase-001", AsOf: now,
		Approval: &ApprovalEvidence{MaxTotal: 3000, Currency: "usd", SingleUse: true, ExpectedUnits: 1, RevokeOnFullRefund: true},
		Provider: &ProviderEvidence{State: "refunded", Refunded: &refund, BilledUnits: &billed,
			Charges: []Charge{{"ch_1", "order", "usd", 2500}, {"ch_2", "other", "usd", 2500}}},
		Ledger:   &LedgerEvidence{OrderID: "order", Currency: "usd", Captured: 2500, Refunded: &zero, State: "succeeded", Deadline: now},
		Delivery: &DeliveryEvidence{MeteredUnits: &metered, EntitlementActive: &active, Deadline: now.Add(time.Hour)},
	}
	report, err := Evaluate(evidence)
	if err != nil {
		t.Fatal(err)
	}
	expected := []FindingStatus{StatusMismatch, StatusMismatch, StatusMismatch, StatusPending, StatusMismatch, StatusMismatch, StatusMismatch, StatusMatched, StatusMismatch, StatusMismatch}
	for i, want := range expected {
		if got := report.Findings[i]; got.Status != want {
			t.Errorf("%s = %s, want %s", got.RuleID, got.Status, want)
		}
	}
	evidence.AsOf = evidence.Delivery.Deadline
	report, err = Evaluate(evidence)
	if err != nil || report.Findings[3].Status != StatusMismatch {
		t.Fatalf("deadline evaluation: %+v, %v", report, err)
	}
	evidence.Provider = nil
	report, err = Evaluate(evidence)
	if err != nil || !report.Unresolved || report.Findings[0].Status != StatusNeedsReview {
		t.Fatalf("missing provider evidence: %+v, %v", report, err)
	}
}
