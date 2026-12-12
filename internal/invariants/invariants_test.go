package invariants

import (
	"strings"
	"testing"

	"intentguard.ai/internal/trace"
)

func TestCatalogHas30Invariants(t *testing.T) {
	c := NewCatalog()
	if len(c.IDs()) != 30 {
		t.Errorf("expected 30 invariants, got %d", len(c.IDs()))
	}
}

func TestCatalogIDs(t *testing.T) {
	c := NewCatalog()
	ids := c.IDs()
	expected := []string{
		"BND-01", "BND-02", "BND-03", "BND-04", "BND-05", "BND-06", "BND-07", "BND-08", "BND-09", "BND-10", "BND-11", "BND-12",
		"LCY-01", "LCY-02", "LCY-03", "LCY-04", "LCY-05", "LCY-06", "LCY-07", "LCY-08", "LCY-09", "LCY-10", "LCY-11", "LCY-12", "LCY-13", "LCY-14", "LCY-15", "LCY-16", "LCY-17", "LCY-18",
	}
	if len(ids) != len(expected) {
		t.Fatalf("expected %d IDs, got %d", len(expected), len(ids))
	}
	for i, id := range expected {
		if ids[i] != id {
			t.Errorf("expected %s at position %d, got %s", id, i, ids[i])
		}
	}
}

func TestLCY03DuplicateFulfillment(t *testing.T) {
	inv := NewLCY03()
	events := []trace.Event{
		{Actor: "merchant", EventType: trace.EventFulfillmentEffect, Origin: trace.OriginMerchantObservation},
		{Actor: "merchant", EventType: trace.EventFulfillmentEffect, Origin: trace.OriginMerchantObservation},
	}
	violations := inv.Check(events, CheckContext{})
	if len(violations) != 1 {
		t.Errorf("expected 1 violation, got %d", len(violations))
	}
	if violations[0].InvariantID != "LCY-03" {
		t.Errorf("expected LCY-03, got %s", violations[0].InvariantID)
	}
}

func TestLCY03SingleFulfillmentClean(t *testing.T) {
	inv := NewLCY03()
	events := []trace.Event{
		{Actor: "merchant", EventType: trace.EventFulfillmentEffect, Origin: trace.OriginMerchantObservation},
	}
	violations := inv.Check(events, CheckContext{})
	if len(violations) != 0 {
		t.Errorf("expected 0 violations, got %d", len(violations))
	}
}

func TestBND07SingleUseViolation(t *testing.T) {
	inv := NewBND07()
	events := []trace.Event{
		{Seq: 1, EventType: trace.EventApprovalConsumed, PayloadRedacted: []byte(`{"approval_id":"a","reuse_allowed":false,"account":"acct_a","payment_id":"pi_1","evidence_id":"event1","state":"captured"}`)},
		{Seq: 2, EventType: trace.EventApprovalConsumed, PayloadRedacted: []byte(`{"approval_id":"a","reuse_allowed":false,"account":"acct_a","payment_id":"pi_1","evidence_id":"event2","state":"captured"}`)},
		{Seq: 3, EventType: trace.EventApprovalConsumed, PayloadRedacted: []byte(`{"approval_id":"b","reuse_allowed":false,"account":"acct_a","payment_id":"pi_2","evidence_id":"event3","state":"captured"}`)},
		{Seq: 4, EventType: trace.EventApprovalConsumed, PayloadRedacted: []byte(`{"approval_id":"a","reuse_allowed":false,"account":"acct_a","payment_id":"pi_3","evidence_id":"event4","state":"captured"}`)},
		{Seq: 5, EventType: trace.EventApprovalConsumed, PayloadRedacted: []byte(`{"approval_id":"grant","reuse_allowed":true,"account":"acct_a","payment_id":"pi_1","evidence_id":"event1","state":"captured"}`)},
		{Seq: 6, EventType: trace.EventApprovalConsumed, PayloadRedacted: []byte(`{"approval_id":"grant","reuse_allowed":true,"account":"acct_a","payment_id":"pi_2","evidence_id":"event3","state":"captured"}`)},
		{Seq: 7, EventType: trace.EventApprovalConsumed},
	}
	violations := inv.Check(events, CheckContext{})
	if len(violations) != 2 {
		t.Fatalf("expected one conflict and one indeterminate finding, got %+v", violations)
	}
	if violations[0].InvariantID != "BND-07" {
		t.Errorf("expected BND-07, got %s", violations[0].InvariantID)
	}
	if violations[0].Severity != "error" || violations[1].Severity != "indeterminate" {
		t.Fatalf("unexpected findings: %+v", violations)
	}
}

func TestBND10TaintViolation(t *testing.T) {
	inv := NewBND10()
	events := []trace.Event{
		{Actor: "tool", EventType: trace.EventPaymentCreate, Origin: trace.OriginAgentTool, PayloadDigest: []byte("tool-output")},
	}
	violations := inv.Check(events, CheckContext{})
	if len(violations) != 1 {
		t.Errorf("expected 1 violation, got %d", len(violations))
	}
	if violations[0].InvariantID != "BND-10" {
		t.Errorf("expected BND-10, got %s", violations[0].InvariantID)
	}
}

func TestBND11RevocationViolation(t *testing.T) {
	inv := NewBND11()
	events := []trace.Event{
		{Seq: 1, Actor: "user", EventType: trace.EventApprovalRevoked, Origin: trace.OriginUserApproval, PayloadRedacted: []byte(`{"approval_id":"a"}`)},
		{Seq: 2, Actor: "merchant", EventType: trace.EventPaymentConfirm, Origin: trace.OriginMerchantObservation, PayloadRedacted: []byte(`{"approval_id":"a"}`)},
	}
	violations := inv.Check(events, CheckContext{})
	if len(violations) != 1 || violations[0].Severity != "error" {
		t.Errorf("expected 1 violation, got %d", len(violations))
	}
}

func TestBND11NoViolationBeforeRevocation(t *testing.T) {
	inv := NewBND11()
	events := []trace.Event{
		{Seq: 1, Actor: "merchant", EventType: trace.EventPaymentConfirm, Origin: trace.OriginMerchantObservation, PayloadRedacted: []byte(`{"approval_id":"a"}`)},
		{Seq: 2, Actor: "user", EventType: trace.EventApprovalRevoked, Origin: trace.OriginUserApproval, PayloadRedacted: []byte(`{"approval_id":"a"}`)},
		{Seq: 3, Actor: "merchant", EventType: trace.EventPaymentConfirm, Origin: trace.OriginMerchantObservation, PayloadRedacted: []byte(`{"approval_id":"b"}`)},
	}
	violations := inv.Check(events, CheckContext{})
	if len(violations) != 0 {
		t.Errorf("expected 0 violations, got %d", len(violations))
	}
}

func TestBND11MissingApprovalIdentity(t *testing.T) {
	got := NewBND11().Check([]trace.Event{{Seq: 1, EventType: trace.EventPaymentConfirm}}, CheckContext{})
	if len(got) != 1 || got[0].Severity != "indeterminate" {
		t.Fatalf("missing approval identity: %+v", got)
	}
}

func TestBND09ExactPriorApproval(t *testing.T) {
	base := `{"phase":"request_written","approval_id":"a","approved_cart_hash":"cart","quote_fingerprint":"approved","dispatch_fingerprint":"approved","cart_valid":true,"quote_approved_at":"2026-01-01T00:00:00Z","observed_at":"2026-01-01T00:00:01Z"}`
	for _, tc := range []struct{ name, payload, severity string }{
		{"valid", base, ""},
		{"substitution", strings.Replace(base, `"dispatch_fingerprint":"approved"`, `"dispatch_fingerprint":"different"`, 1), "error"},
		{"too_late", strings.Replace(base, "00:00:00Z", "00:00:02Z", 1), "error"},
		{"missing", `{"phase":"request_written"}`, "indeterminate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NewBND09().Check([]trace.Event{{Seq: 1, EventType: trace.EventPaymentConfirm, PayloadRedacted: []byte(tc.payload)}}, CheckContext{})
			if tc.severity == "" && len(got) == 0 {
				return
			}
			if len(got) != 1 || got[0].Severity != tc.severity {
				t.Fatalf("wanted %q, got %+v", tc.severity, got)
			}
		})
	}
}

func TestCatalogCheckAll(t *testing.T) {
	c := NewCatalog()
	events := []trace.Event{
		{Actor: "merchant", EventType: trace.EventFulfillmentEffect, Origin: trace.OriginMerchantObservation},
		{Actor: "merchant", EventType: trace.EventFulfillmentEffect, Origin: trace.OriginMerchantObservation},
	}
	violations := c.CheckAll(events, CheckContext{})
	var foundLCY03 bool
	for _, v := range violations {
		if v.InvariantID == "LCY-03" {
			foundLCY03 = true
		}
	}
	if !foundLCY03 {
		t.Error("expected LCY-03 violation in catalog check")
	}
}

func TestDuplicateEventUsesCausalReference(t *testing.T) {
	events := []trace.Event{
		{Seq: 1, EventType: trace.EventFulfillmentEffect, ProviderEventID: "event-a"},
		{Seq: 2, EventType: trace.EventFulfillmentEffect, ProviderEventID: "event-b"},
		{Seq: 3, EventType: trace.EventFulfillmentEffect, ProviderEventID: "event-a"},
	}
	violations := NewLCY04().Check(events, CheckContext{})
	if len(violations) != 1 || violations[0].EventRefs[0] != 1 || violations[0].EventRefs[1] != 3 {
		t.Fatalf("unexpected violations: %+v", violations)
	}
}

func TestDuplicateEventDistinguishesManagedEffects(t *testing.T) {
	receipt := trace.Event{Seq: 1, EventType: trace.EventOrdinaryFulfillment,
		ProviderEventID: "evt_capture", LogicalPurchaseID: "purchase",
		PayloadRedacted: []byte(`{"account":"acct_fixture","effect_key":"purchase_receipt"}`)}
	entitlement := receipt
	entitlement.Seq = 2
	entitlement.PayloadRedacted = []byte(`{"account":"acct_fixture","effect_key":"entitlement:purchase"}`)
	replay := receipt
	replay.Seq = 3
	missing := receipt
	missing.Seq, missing.ProviderEventID = 4, ""
	monitor := NewLCY04()
	if findings := monitor.Check([]trace.Event{receipt, entitlement}, CheckContext{}); len(findings) != 0 {
		t.Fatalf("distinct effects from the same capture: %+v", findings)
	}
	findings := monitor.Check([]trace.Event{receipt, entitlement, replay, missing}, CheckContext{})
	if len(findings) != 2 || findings[0].Severity != "error" || len(findings[0].EventRefs) != 2 ||
		findings[0].EventRefs[0] != 1 || findings[0].EventRefs[1] != 3 || findings[1].Severity != "indeterminate" {
		t.Fatalf("expected duplicate and missing evidence findings: %+v", findings)
	}
}

func TestRetrySafetyTracksManagedDispatchBindings(t *testing.T) {
	key := strings.Repeat("ab", 32)
	capture := trace.Event{Seq: 1, EventType: trace.EventPaymentCapture, Origin: trace.OriginMerchantObservation,
		LogicalPurchaseID: "purchase", ProviderObjectRef: "pi_fixture",
		PayloadRedacted: []byte(`{"phase":"request_written","account":"acct_fixture","approval_id":"approval","dispatch_fingerprint":"quote","dispatch_amount_minor":1500,"request_key_sha256":"` + key + `"}`)}
	retry := capture
	retry.Seq = 2
	confirm := capture
	confirm.Seq, confirm.EventType = 3, trace.EventPaymentConfirm
	confirm.PayloadRedacted = []byte(strings.ReplaceAll(string(capture.PayloadRedacted), key, strings.Repeat("cd", 32)))
	monitor := NewLCY07()
	if findings := monitor.Check([]trace.Event{capture, retry, confirm}, CheckContext{}); len(findings) != 0 {
		t.Fatalf("stable retry and separate confirmation: %+v", findings)
	}
	retry.PayloadRedacted = []byte(strings.ReplaceAll(string(capture.PayloadRedacted), key, strings.Repeat("cd", 32)))
	missing := capture
	missing.Seq = 4
	missing.PayloadRedacted = []byte(strings.ReplaceAll(string(capture.PayloadRedacted), key, ""))
	findings := monitor.Check([]trace.Event{capture, retry, missing}, CheckContext{})
	if len(findings) != 2 || findings[0].Severity != "error" || len(findings[0].EventRefs) != 2 ||
		findings[0].EventRefs[0] != 1 || findings[0].EventRefs[1] != 2 || findings[1].Severity != "indeterminate" {
		t.Fatalf("expected key mismatch and missing evidence findings: %+v", findings)
	}
}

func TestDispatchProvenanceChecksValuesAlongsideSources(t *testing.T) {
	key := strings.Repeat("ab", 32)
	payload := `{"phase":"transport_gate","account":"acct_fixture","currency":"usd","approval_id":"approval",
		"request_key_sha256":"` + key + `","dispatch_amount_minor":1500,
		"transport_provenance":{"operation":"confirm","amount_minor":1500,"currency":"usd","payment_id":"pi_fixture",
		"account":"acct_fixture","key_sha256":"` + key + `","approval_id":"approval","purchase_id":"purchase","revoked":false,
		"field_sources":{"operation":"managed_dispatch","amount_minor":"sealed_quote","currency":"sealed_quote_and_provider_snapshot",
		"payment_id":"durable_attempt_and_provider_snapshot","account":"authenticated_provider_and_registry","key_sha256":"stable_dispatch_key",
		"approval_id":"immutable_claim","purchase_id":"immutable_claim","revoked":"locked_authorization"}}}`
	event := trace.Event{Seq: 1, EventType: trace.EventPaymentConfirm, LogicalPurchaseID: "purchase",
		ProviderObjectRef: "pi_fixture", PayloadRedacted: []byte(payload)}
	monitor := NewBND10()
	if findings := monitor.Check([]trace.Event{event}, CheckContext{}); len(findings) != 0 {
		t.Fatalf("matched source and value evidence: %+v", findings)
	}
	event.PayloadRedacted = []byte(strings.Replace(payload, `"amount_minor":1500`, `"amount_minor":1499`, 1))
	findings := monitor.Check([]trace.Event{event}, CheckContext{})
	if len(findings) != 1 || findings[0].Severity != "error" {
		t.Fatalf("expected field value mismatch: %+v", findings)
	}
}

func TestApprovalReplayRequiresValidRejectedRequestDigest(t *testing.T) {
	claim := trace.Event{Seq: 1, EventType: trace.EventApprovalReplay, LogicalPurchaseID: "winner",
		PayloadRedacted: []byte(`{"phase":"claim_accepted","approval_id":"approval"}`)}
	replay := trace.Event{Seq: 2, EventType: trace.EventApprovalReplay, LogicalPurchaseID: "winner"}
	monitor := NewBND12()
	for _, digest := range []string{strings.Repeat("a", 64), strings.Repeat("z", 64)} {
		replay.PayloadRedacted = []byte(`{"phase":"replay_rejected","approval_id":"approval","transport_provenance":{
			"rejected_purchase_id":"other","rejected_key_sha256":"` + digest + `"}}`)
		findings := monitor.Check([]trace.Event{claim, replay}, CheckContext{})
		if strings.HasPrefix(digest, "a") && len(findings) != 0 {
			t.Fatalf("valid rejected replay returned findings: %+v", findings)
		}
		if strings.HasPrefix(digest, "z") && (len(findings) != 1 || findings[0].Severity != "indeterminate") {
			t.Fatalf("invalid digest counted as replay verification: %+v", findings)
		}
	}
}
