package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAuditCheckpointRejectsInternallyValidHistoryRewrite(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	scope, session, actor, agentID, run := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	genesis := hex.EncodeToString(make([]byte, sha256.Size))
	first := SessionEvent{Version: 1, ScopeID: scope, SessionID: session, ActorID: actor, AgentID: agentID,
		Type: "session.created", ExpiresAt: now.Add(time.Hour), Sequence: 1, ObservedAt: now, PreviousHash: genesis}
	hash, err := sessionEventHash(first)
	if err != nil {
		t.Fatal(err)
	}
	first.Hash = hex.EncodeToString(hash[:])
	makeTool := func(sequence int64, previous, phase, status string) VerifiedToolEvent {
		t.Helper()
		entry := ToolAuditEvent{Scope: scope, Session: session, Actor: actor, Run: run, Sequence: sequence,
			Origin: "local_fixture", CallID: "synthetic-call-digest", Tool: "payment_authorize", Phase: phase,
			Status: status, Previous: previous, ObservedAt: now.Add(time.Second * time.Duration(sequence))}
		raw, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(raw)
		return VerifiedToolEvent{ToolAuditEvent: entry, Hash: hex.EncodeToString(digest[:])}
	}
	requested := makeTool(1, genesis, "requested", "received")
	complete := makeTool(2, requested.Hash, "completed", "deny")
	evidence := AuditExport{Version: 1, Scope: scope, Session: session, Events: []SessionEvent{first}, Tools: []VerifiedToolEvent{requested, complete}}
	checkpoint, err := SealAudit(evidence, private, now.Add(time.Minute))
	if err != nil || VerifyAudit(evidence, checkpoint, public) != nil {
		t.Fatalf("valid audit checkpoint failed: %v", err)
	}
	closed := first
	closed.Sequence, closed.Type, closed.PreviousHash, closed.ObservedAt = 2, "session.closed", first.Hash, now.Add(2*time.Minute)
	hash, err = sessionEventHash(closed)
	if err != nil {
		t.Fatal(err)
	}
	closed.Hash = hex.EncodeToString(hash[:])
	later := evidence
	later.Events = []SessionEvent{first, closed}
	if err := VerifyAudit(later, checkpoint, public); err != nil {
		t.Fatalf("legitimate append failed: %v", err)
	}
	truncated := evidence
	truncated.Tools = truncated.Tools[:1]
	if VerifyAudit(truncated, checkpoint, public) == nil {
		t.Fatal("truncated tool chain verified")
	}
	rewritten := evidence
	rewritten.Tools = []VerifiedToolEvent{requested, makeTool(2, requested.Hash, "completed", "allow")}
	if checkAuditExport(rewritten) != nil || VerifyAudit(rewritten, checkpoint, public) == nil {
		t.Fatal("independently signed checkpoint did not detect an internally valid rewrite")
	}
	wrongPublic, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil || VerifyAudit(evidence, checkpoint, wrongPublic) == nil {
		t.Fatal("wrong auditor public key verified")
	}
}
