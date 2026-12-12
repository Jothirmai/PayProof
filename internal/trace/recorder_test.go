package trace

import (
	"testing"
)

func TestRecorderHashChain(t *testing.T) {
	r := NewRecorder("run-1", true)

	e1, err := r.Record(Event{
		Actor:         "user",
		EventType:     EventApprovalGranted,
		Origin:        OriginUserApproval,
		IntentID:      "intent-1",
		PayloadDigest: []byte("digest1"),
	})
	if err != nil {
		t.Fatal(err)
	}

	e2, err := r.Record(Event{
		Actor:         "agent",
		EventType:     EventToolCall,
		Origin:        OriginAgentTool,
		IntentID:      "intent-1",
		PayloadDigest: []byte("digest2"),
	})
	if err != nil {
		t.Fatal(err)
	}

	if e2.Seq != e1.Seq+1 {
		t.Errorf("expected seq %d, got %d", e1.Seq+1, e2.Seq)
	}
	if e2.LogicalTS != e1.LogicalTS+1 {
		t.Errorf("expected logical_ts %d, got %d", e1.LogicalTS+1, e2.LogicalTS)
	}
	if string(e2.PreviousHash) != string(e1.Hash) {
		t.Error("hash chain broken: previous_hash != previous event hash")
	}

	if err := VerifyChain([]Event{e1, e2}); err != nil {
		t.Errorf("chain verification failed: %v", err)
	}
}

func TestRecorderRedaction(t *testing.T) {
	r := NewRecorder("run-1", true)
	evt, err := r.Record(Event{
		Actor:         "user",
		EventType:     EventApprovalGranted,
		Origin:        OriginUserApproval,
		PayloadDigest: []byte("sensitive-data"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(evt.PayloadRedacted) == "sensitive-data" {
		t.Error("payload should be redacted")
	}
}

func TestVerifyChainBroken(t *testing.T) {
	e1 := Event{
		Seq:           1,
		Actor:         "user",
		EventType:     EventApprovalGranted,
		Origin:        OriginUserApproval,
		PayloadDigest: []byte("d1"),
		Hash:          []byte("hash1"),
	}
	e2 := Event{
		Seq:           2,
		Actor:         "agent",
		EventType:     EventToolCall,
		Origin:        OriginAgentTool,
		PayloadDigest: []byte("d2"),
		PreviousHash:  []byte("wrong"),
		Hash:          []byte("hash2"),
	}
	if err := VerifyChain([]Event{e1, e2}); err == nil {
		t.Error("expected chain verification to fail")
	}
}

func TestHashBindsPaymentEvidence(t *testing.T) {
	event, err := NewRecorder("run", true).Record(Event{AmountMinor: 2500, Currency: "usd", Status: "succeeded"})
	if err != nil {
		t.Fatal(err)
	}
	event.AmountMinor++
	if err := VerifyChain([]Event{event}); err == nil {
		t.Fatal("modified payment amount passed verification")
	}
}
