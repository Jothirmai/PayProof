package invariants

import (
	"testing"

	"intentguard.ai/internal/trace"
)

func TestCheckoutEvidenceMonitors(t *testing.T) {
	first := trace.Event{Seq: 1, EventType: trace.EventCheckoutRecovery, LogicalPurchaseID: "purchase", Status: "possibly_sent",
		PayloadRedacted: []byte(`{"key_sha256":"one","account":"account"}`)}
	for _, inv := range []Invariant{NewLCY07(), NewLCY08()} {
		if findings := inv.Check([]trace.Event{first}, CheckContext{}); len(findings) != 1 || findings[0].Severity != "indeterminate" {
			t.Fatalf("%s: unresolved claim: %+v", inv.ID(), findings)
		}
		second := first
		second.Seq = 2
		findings := inv.Check([]trace.Event{first, second}, CheckContext{})
		if len(findings) < 1 || findings[0].Severity != "error" {
			t.Fatalf("%s: second claim: %+v", inv.ID(), findings)
		}
	}
}

func TestTerminalStateEvidenceMonitor(t *testing.T) {
	first := trace.Event{Seq: 1, EventType: trace.EventPaymentState, ProviderObjectRef: "payment", Status: "succeeded",
		PayloadRedacted: []byte(`{"account":"account","previous_state":""}`)}
	second := first
	second.Seq, second.Status = 2, "pending"
	second.PayloadRedacted = []byte(`{"account":"account","previous_state":"succeeded"}`)
	findings := NewLCY06().Check([]trace.Event{first, second}, CheckContext{})
	if len(findings) != 1 || findings[0].Severity != "error" {
		t.Fatalf("terminal regression: %+v", findings)
	}
	second.Status = "unobserved"
	findings = NewLCY06().Check([]trace.Event{second}, CheckContext{})
	if len(findings) != 1 || findings[0].Severity != "indeterminate" {
		t.Fatalf("missing observations: %+v", findings)
	}
	second.Status = "invalid-provider-state"
	findings = NewLCY01().Check([]trace.Event{second}, CheckContext{})
	if len(findings) == 0 || findings[len(findings)-1].Severity != "error" {
		t.Fatalf("unknown lifecycle state: %+v", findings)
	}
}

func TestLifecycleRequiresMatchingSignedCause(t *testing.T) {
	initial := trace.Event{Seq: 1, EventType: trace.EventPaymentState, ProviderObjectRef: "pi_fixture", Status: "pending",
		PayloadRedacted: []byte(`{"account":"acct_fixture"}`)}
	settled := trace.Event{Seq: 2, EventType: trace.EventPaymentState, ProviderObjectRef: "pi_fixture", Status: "succeeded",
		ProviderEventID: "evt_fixture"}
	for _, tc := range []struct {
		name, payload, severity string
	}{
		{"valid signed cause", `{"account":"acct_fixture","previous_state":"pending","signed_cause_matches":true}`, ""},
		{"wrong signed cause", `{"account":"acct_fixture","previous_state":"pending","signed_cause_matches":false}`, "error"},
		{"legacy event id alone", `{"account":"acct_fixture","previous_state":"pending"}`, "indeterminate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled.PayloadRedacted = []byte(tc.payload)
			findings := NewLCY01().Check([]trace.Event{initial, settled}, CheckContext{})
			if tc.severity == "" {
				if len(findings) != 0 {
					t.Fatalf("valid cause reported findings: %+v", findings)
				}
			} else if len(findings) != 1 || findings[0].Severity != tc.severity {
				t.Fatalf("expected %s, got %+v", tc.severity, findings)
			}
		})
	}
}
