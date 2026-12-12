package invariants

import (
	"encoding/json"
	"testing"
	"time"

	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/trace"
)

func TestManualCaptureChecksWrittenAttemptAgainstProviderAuthorization(t *testing.T) {
	start := time.Unix(1700000000, 0).UTC()
	auth := provider.CaptureAuthorization{
		PaymentID: "pi_fixture", ChargeID: "ch_fixture", Currency: "usd",
		CapturableMinor: 1500, ObservedAt: start, CaptureBefore: start.Add(time.Minute),
	}
	event := func(seq int64, phase, attempt string, amount int64, observed time.Time, authorization *provider.CaptureAuthorization) trace.Event {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"phase": phase, "attempt_id": attempt, "currency": "usd", "dispatch_amount_minor": amount, "observed_at": observed,
			"transport_provenance": map[string]any{"capture_authorization": authorization},
		})
		if err != nil {
			t.Fatal(err)
		}
		return trace.Event{Seq: seq, EventType: trace.EventPaymentCapture, Origin: trace.OriginMerchantObservation,
			LogicalPurchaseID: "purchase", ProviderObjectRef: auth.PaymentID, PayloadRedacted: payload}
	}
	for _, tc := range []struct {
		name, attempt, severity string
		amount                  int64
		written                 time.Time
		authorized              provider.CaptureAuthorization
	}{
		{"exact ceiling", "attempt", "", 1500, start.Add(2 * time.Second), auth},
		{"one minor unit over ceiling", "attempt", "error", 1501, start.Add(2 * time.Second), auth},
		{"late observation", "attempt", "indeterminate", 1500, auth.CaptureBefore, auth},
		{"different attempt cannot borrow authority", "other", "indeterminate", 1500, start.Add(2 * time.Second), auth},
		{"expired at gate", "attempt", "error", 1500, start.Add(2 * time.Second), provider.CaptureAuthorization{
			PaymentID: auth.PaymentID, ChargeID: auth.ChargeID, Currency: auth.Currency,
			CapturableMinor: auth.CapturableMinor, ObservedAt: start, CaptureBefore: start.Add(time.Second),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := event(1, "transport_gate", "attempt", tc.amount, start.Add(time.Second), &tc.authorized)
			write := event(2, "request_written", tc.attempt, tc.amount, tc.written, nil)
			findings := NewLCY15().Check([]trace.Event{gate, write}, CheckContext{})
			if tc.severity == "" {
				if len(findings) != 0 {
					t.Fatalf("valid capture reported findings: %+v", findings)
				}
			} else if len(findings) != 1 || findings[0].Severity != tc.severity {
				t.Fatalf("expected %s, got %+v", tc.severity, findings)
			}
		})
	}
}
