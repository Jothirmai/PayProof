package agent

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
)

type SessionEvent struct {
	Version      int       `json:"version"`
	ScopeID      uuid.UUID `json:"scope_id"`
	SessionID    uuid.UUID `json:"session_id"`
	AgentID      uuid.UUID `json:"agent_id"`
	ExpiresAt    time.Time `json:"session_expires_at"`
	Sequence     int64     `json:"sequence"`
	ActorID      uuid.UUID `json:"actor_id"`
	Type         string    `json:"type"`
	ObservedAt   time.Time `json:"observed_at"`
	PreviousHash string    `json:"previous_hash"`
	Hash         string    `json:"hash"`
}

// sessionEventHash hashes the v1 JSON envelope with an empty hash field.
func sessionEventHash(event SessionEvent) ([32]byte, error) {
	event.Hash = ""
	event.ObservedAt = event.ObservedAt.UTC()
	event.ExpiresAt = event.ExpiresAt.UTC()
	body, err := json.Marshal(event)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(body), nil
}

func appendSessionEvent(ctx context.Context, tx *sql.Tx, p auth.Principal, session Session, kind string, observedAt time.Time) error {
	var previousSequence int64
	previousHash := make([]byte, sha256.Size)
	// The caller owns the new session row or holds its update lock.
	err := tx.QueryRowContext(ctx, `
		SELECT sequence, hash FROM at_session_audit
		WHERE scope_id = $1 AND session_id = $2 ORDER BY sequence DESC LIMIT 1`,
		p.Scope, session.ID).Scan(&previousSequence, &previousHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	event := SessionEvent{
		Version: 1, ScopeID: p.Scope, SessionID: session.ID, AgentID: session.AgentID,
		ExpiresAt: session.ExpiresAt, Sequence: previousSequence + 1,
		ActorID: p.ID, Type: kind, ObservedAt: observedAt, PreviousHash: hex.EncodeToString(previousHash),
	}
	hash, err := sessionEventHash(event)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO at_session_audit (scope_id, session_id, sequence, actor_id, event_type, observed_at, previous_hash, hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		event.ScopeID, event.SessionID, event.Sequence, event.ActorID, event.Type, event.ObservedAt,
		previousHash, hash[:])
	return err
}

type auditQuery interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (store Sessions) Audit(ctx context.Context, p auth.Principal, id uuid.UUID) ([]SessionEvent, error) {
	return readSessionAudit(ctx, store.DB, p, id)
}

func readSessionAudit(ctx context.Context, db auditQuery, p auth.Principal, id uuid.UUID) ([]SessionEvent, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT s.id, s.agent_id, s.expires_at, s.controller_id, s.created_at, s.ended_at, s.terminal_state,
		       e.sequence, e.actor_id, e.event_type, e.observed_at, e.previous_hash, e.hash
		FROM at_sessions s LEFT JOIN at_session_audit e
		  ON e.scope_id = s.scope_id AND e.session_id = s.id
		WHERE s.scope_id = $1 AND s.id = $2 AND (s.controller_id = $3 OR $4)
		ORDER BY e.sequence LIMIT 3`, p.Scope, id, p.ID, p.Role == auth.Auditor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []SessionEvent
	var terminal sql.NullString
	previousHash := hex.EncodeToString(make([]byte, sha256.Size))
	for rows.Next() {
		event := SessionEvent{Version: 1, ScopeID: p.Scope}
		var sequence sql.NullInt64
		var actor uuid.NullUUID
		var kind sql.NullString
		var at sql.NullTime
		var endedAt sql.NullTime
		var controller uuid.UUID
		var createdAt time.Time
		var prior, hash []byte
		if err := rows.Scan(&event.SessionID, &event.AgentID, &event.ExpiresAt, &controller, &createdAt, &endedAt, &terminal,
			&sequence, &actor, &kind, &at, &prior, &hash); err != nil {
			return nil, err
		}
		if !sequence.Valid || len(events) == 2 {
			return nil, errors.New("invalid session audit length")
		}
		event.Sequence, event.ActorID, event.Type, event.ObservedAt = sequence.Int64, actor.UUID, kind.String, at.Time.UTC()
		event.ExpiresAt = event.ExpiresAt.UTC()
		event.PreviousHash, event.Hash = hex.EncodeToString(prior), hex.EncodeToString(hash)
		expectedType, expectedTime := "session.created", createdAt
		if len(events) == 1 {
			expectedType, expectedTime = "session."+terminal.String, endedAt.Time
		}
		actual, err := sessionEventHash(event)
		if err != nil {
			return nil, err
		}
		if event.ActorID != controller || event.Type != expectedType || !event.ObservedAt.Equal(expectedTime) ||
			event.Sequence != int64(len(events)+1) || event.PreviousHash != previousHash || event.Hash != hex.EncodeToString(actual[:]) {
			return nil, errors.New("session audit integrity check failed")
		}
		previousHash = event.Hash
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, ErrNotFound
	}
	if terminal.Valid != (len(events) == 2) {
		return nil, errors.New("invalid session audit length")
	}
	return events, nil
}
