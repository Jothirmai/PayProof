package invariants

import (
	"encoding/json"
	"intentguard.ai/internal/trace"
	"testing"
	"time"
)

func TestBND06ExplicitExpiryBoundary(t *testing.T) {
	issued := time.Unix(1000, 0).UTC()
	deadline := issued.Add(time.Minute)
	for _, operation := range []string{trace.EventPaymentConfirm, trace.EventPaymentCapture} {
		for _, tc := range []struct {
			phase    string
			at       time.Time
			severity string
		}{
			{"request_started", deadline.Add(-time.Nanosecond), ""},
			{"request_started", deadline, "error"},
			{"request_started", deadline.Add(time.Nanosecond), "error"},
			{"request_started", time.Time{}, "indeterminate"},
			{"transport_gate", deadline.Add(-time.Second), "indeterminate"},
			{"prepared", deadline.Add(time.Second), ""},
		} {
			payload, err := json.Marshal(map[string]any{"phase": tc.phase, "approval_issued_at": issued, "deadline_at": deadline, "attempted_at": tc.at})
			if err != nil {
				t.Fatal(err)
			}
			got := NewBND06().Check([]trace.Event{{Seq: 1, EventType: operation, PayloadRedacted: payload},
				{Seq: 2, EventType: trace.EventProviderEvent, ObservedAt: deadline.Add(time.Hour)}}, CheckContext{})
			if tc.severity == "" {
				if len(got) != 0 {
					t.Fatalf("%s %s: %+v", operation, tc.phase, got)
				}
				continue
			}
			if len(got) != 1 || got[0].Severity != tc.severity || len(got[0].EventRefs) != 1 || got[0].EventRefs[0] != 1 {
				t.Fatalf("%s %s: %+v", operation, tc.phase, got)
			}
		}
	}
}
