package agent

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
)

const sessionTTL = 15 * time.Minute

var (
	ErrForbidden = errors.New("session action requires a controller")
	ErrNotFound  = errors.New("agent or session not found")
	ErrConflict  = errors.New("session operation conflicts with existing state")
)

type Session struct {
	ID        uuid.UUID  `json:"id"`
	AgentID   uuid.UUID  `json:"agent_id"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

type Sessions struct {
	DB *sql.DB
}

const sessionColumns = `id, agent_id,
	COALESCE(terminal_state, CASE WHEN clock_timestamp() >= expires_at THEN 'expired' ELSE 'active' END),
	created_at, expires_at, ended_at`

func scanSession(row *sql.Row) (Session, error) {
	var s Session
	err := row.Scan(&s.ID, &s.AgentID, &s.Status, &s.CreatedAt, &s.ExpiresAt, &s.EndedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	s.CreatedAt = s.CreatedAt.UTC()
	s.ExpiresAt = s.ExpiresAt.UTC()
	if s.EndedAt != nil {
		utc := s.EndedAt.UTC()
		s.EndedAt = &utc
	}
	return s, err
}

func (store Sessions) Start(ctx context.Context, p auth.Principal, agentID uuid.UUID, key string) (Session, bool, error) {
	if p.Role != auth.Controller {
		return Session{}, false, ErrForbidden
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, false, err
	}
	defer tx.Rollback()

	digest := sha256.Sum256([]byte(key))
	s, err := scanSession(tx.QueryRowContext(ctx, `
		WITH started AS (SELECT clock_timestamp() AS at)
		INSERT INTO at_sessions (scope_id, id, agent_id, controller_id, create_key_digest, created_at, expires_at)
		SELECT a.scope_id, $4, a.id, a.controller_id, $5, started.at,
		       started.at + ($6::bigint * interval '1 second')
		FROM at_agents a CROSS JOIN started
		WHERE a.scope_id = $1 AND a.id = $2 AND a.controller_id = $3 AND a.disabled_at IS NULL
		ON CONFLICT (scope_id, controller_id, create_key_digest) DO NOTHING
		RETURNING `+sessionColumns,
		p.Scope, agentID, p.ID, uuid.New(), digest[:], int64(sessionTTL/time.Second)))
	created := err == nil
	if errors.Is(err, ErrNotFound) {
		s, err = scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionColumns+`
			FROM at_sessions WHERE scope_id = $1 AND controller_id = $2 AND create_key_digest = $3`,
			p.Scope, p.ID, digest[:]))
		if err == nil && s.AgentID != agentID {
			return Session{}, false, ErrConflict
		}
	}
	if err != nil {
		return Session{}, false, err
	}
	if created {
		if err := appendSessionEvent(ctx, tx, p, s, "session.created", s.CreatedAt); err != nil {
			return Session{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Session{}, false, err
	}
	return s, created, nil
}

func (store Sessions) Get(ctx context.Context, p auth.Principal, id uuid.UUID) (Session, error) {
	return scanSession(store.DB.QueryRowContext(ctx, `SELECT `+sessionColumns+`
		FROM at_sessions WHERE scope_id = $1 AND id = $2 AND (controller_id = $3 OR $4)`,
		p.Scope, id, p.ID, p.Role == auth.Auditor))
}

func (store Sessions) End(ctx context.Context, p auth.Principal, id uuid.UUID, state string) (Session, error) {
	if p.Role != auth.Controller {
		return Session{}, ErrForbidden
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, err
	}
	defer tx.Rollback()

	s, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionColumns+`
		FROM at_sessions WHERE scope_id = $1 AND id = $2 AND controller_id = $3 FOR UPDATE`,
		p.Scope, id, p.ID))
	if err != nil {
		return Session{}, err
	}
	if s.Status == state {
		return s, tx.Commit()
	}
	if s.Status != "active" {
		return Session{}, ErrConflict
	}
	// Recheck the database clock after lock acquisition and immediately before the update.
	s, err = scanSession(tx.QueryRowContext(ctx, `
		WITH ended AS (SELECT clock_timestamp() AS at)
		UPDATE at_sessions SET terminal_state = $4, ended_at = GREATEST(ended.at, created_at)
		FROM ended WHERE scope_id = $1 AND id = $2 AND controller_id = $3 AND ended.at < expires_at
		RETURNING `+sessionColumns, p.Scope, id, p.ID, state))
	if errors.Is(err, ErrNotFound) {
		return Session{}, ErrConflict
	}
	if err != nil {
		return Session{}, err
	}
	if err := appendSessionEvent(ctx, tx, p, s, "session."+state, *s.EndedAt); err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, err
	}
	return s, nil
}
