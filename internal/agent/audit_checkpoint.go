package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
)

type AuditExport struct {
	Version int                 `json:"version"`
	Scope   uuid.UUID           `json:"scope_id"`
	Session uuid.UUID           `json:"session_id"`
	Events  []SessionEvent      `json:"session_events"`
	Tools   []VerifiedToolEvent `json:"tool_events"`
}

type auditHead struct {
	Sequence int64  `json:"sequence"`
	Hash     string `json:"hash"`
}

type AuditCheckpoint struct {
	Version     int       `json:"version"`
	Scope       uuid.UUID `json:"scope_id"`
	Session     uuid.UUID `json:"session_id"`
	SessionHead auditHead `json:"session_head"`
	ToolHead    auditHead `json:"tool_head"`
	ObservedAt  time.Time `json:"observed_at"`
	Signature   string    `json:"signature"`
}

// ExportAudit pins both streams to the same PostgreSQL snapshot. The exported
// evidence is unsigned. A separate auditor holds the signing key and anchor.
func ExportAudit(ctx context.Context, database *sql.DB, p auth.Principal, session uuid.UUID) (AuditExport, error) {
	if p.Role != auth.Auditor {
		return AuditExport{}, ErrForbidden
	}
	tx, err := database.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return AuditExport{}, err
	}
	defer tx.Rollback()
	evidence := AuditExport{Version: 1, Scope: p.Scope, Session: session}
	evidence.Events, err = readSessionAudit(ctx, tx, p, session)
	if err != nil {
		return AuditExport{}, err
	}
	evidence.Tools, err = readToolAudit(ctx, tx, p, session)
	if err != nil {
		return AuditExport{}, err
	}
	return evidence, tx.Commit()
}

var errAuditChain = errors.New("invalid or inconsistent audit evidence")

func checkAuditExport(e AuditExport) error {
	if e.Version != 1 || e.Scope == uuid.Nil || e.Session == uuid.Nil || len(e.Events) == 0 || len(e.Events) > 2 {
		return errAuditChain
	}
	genesis := hex.EncodeToString(make([]byte, sha256.Size))
	previous := genesis
	first := e.Events[0]
	for i, event := range e.Events {
		if event.Version != 1 || event.ScopeID != e.Scope || event.SessionID != e.Session || event.Sequence != int64(i+1) ||
			event.PreviousHash != previous || event.ActorID != first.ActorID || event.AgentID != first.AgentID ||
			!event.ExpiresAt.Equal(first.ExpiresAt) || event.ObservedAt.Before(first.ObservedAt) {
			return errAuditChain
		}
		if (i == 0 && event.Type != "session.created") || (i == 1 && event.Type != "session.closed" && event.Type != "session.revoked") {
			return errAuditChain
		}
		hash, err := sessionEventHash(event)
		if err != nil || hex.EncodeToString(hash[:]) != event.Hash {
			return errAuditChain
		}
		previous = event.Hash
	}
	previous = genesis
	for i, entry := range e.Tools {
		if entry.Scope != e.Scope || entry.Session != e.Session || entry.Actor != first.ActorID ||
			entry.Sequence != int64(i+1) || entry.Previous != previous ||
			(entry.Origin != "claude" && entry.Origin != "local_fixture") {
			return errAuditChain
		}
		entry.ObservedAt = entry.ObservedAt.UTC()
		raw, err := json.Marshal(entry.ToolAuditEvent)
		if err != nil {
			return errAuditChain
		}
		hash := sha256.Sum256(raw)
		if hex.EncodeToString(hash[:]) != entry.Hash {
			return errAuditChain
		}
		previous = entry.Hash
	}
	return nil
}

func auditHeadAt(count int64, hash func(int64) string) auditHead {
	if count == 0 {
		return auditHead{Hash: hex.EncodeToString(make([]byte, sha256.Size))}
	}
	return auditHead{Sequence: count, Hash: hash(count - 1)}
}

func (c AuditCheckpoint) signingMessage() ([]byte, error) {
	c.Signature = ""
	c.ObservedAt = c.ObservedAt.UTC()
	body, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	return append([]byte("payproof.audit.checkpoint.v1\x00"), body...), nil
}

func SealAudit(e AuditExport, key ed25519.PrivateKey, now time.Time) (AuditCheckpoint, error) {
	if len(key) != ed25519.PrivateKeySize || now.IsZero() {
		return AuditCheckpoint{}, errors.New("valid Ed25519 auditor key and time required")
	}
	if err := checkAuditExport(e); err != nil {
		return AuditCheckpoint{}, err
	}
	checkpoint := AuditCheckpoint{Version: 1, Scope: e.Scope, Session: e.Session, ObservedAt: now.UTC(),
		SessionHead: auditHeadAt(int64(len(e.Events)), func(i int64) string { return e.Events[i].Hash }),
		ToolHead:    auditHeadAt(int64(len(e.Tools)), func(i int64) string { return e.Tools[i].Hash })}
	message, err := checkpoint.signingMessage()
	if err != nil {
		return AuditCheckpoint{}, err
	}
	checkpoint.Signature = hex.EncodeToString(ed25519.Sign(key, message))
	return checkpoint, nil
}

// VerifyAudit accepts valid appends after the signed heads. It rejects an
// earlier or rewritten database export as long as the verifier kept the newer
// checkpoint in independent storage and uses the trusted auditor public key.
func VerifyAudit(e AuditExport, checkpoint AuditCheckpoint, key ed25519.PublicKey) error {
	if len(key) != ed25519.PublicKeySize || checkpoint.Version != 1 || checkpoint.ObservedAt.IsZero() ||
		checkpoint.Scope != e.Scope || checkpoint.Session != e.Session ||
		checkpoint.SessionHead.Sequence < 1 || checkpoint.SessionHead.Sequence > int64(len(e.Events)) ||
		checkpoint.ToolHead.Sequence < 0 || checkpoint.ToolHead.Sequence > int64(len(e.Tools)) {
		return errors.New("checkpoint scope, session, or sequence does not match")
	}
	signature, err := hex.DecodeString(checkpoint.Signature)
	if err != nil {
		return errors.New("invalid checkpoint signature")
	}
	message, err := checkpoint.signingMessage()
	if err != nil || !ed25519.Verify(key, message, signature) {
		return errors.New("invalid checkpoint signature")
	}
	if err := checkAuditExport(e); err != nil {
		return err
	}
	if auditHeadAt(checkpoint.SessionHead.Sequence, func(i int64) string { return e.Events[i].Hash }) != checkpoint.SessionHead ||
		auditHeadAt(checkpoint.ToolHead.Sequence, func(i int64) string { return e.Tools[i].Hash }) != checkpoint.ToolHead {
		return errors.New("audit history does not contain the signed checkpoint")
	}
	return nil
}
