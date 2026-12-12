package agent

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
)

var (
	ErrApprovalDigest   = errors.New("approval must identify the reviewed intent digest")
	ErrApprovalConflict = errors.New("an approval or its request key is already bound")
	ErrApprovalInactive = errors.New("approval requires an active reviewer and session")
	ErrApprovalStale    = errors.New("reviewed terms differ from the current catalog")
)

var reviewDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type Approval struct {
	ID          uuid.UUID  `json:"id"`
	IntentID    uuid.UUID  `json:"intent_id"`
	ApproverID  uuid.UUID  `json:"approver_id"`
	Digest      string     `json:"digest"`
	Status      string     `json:"status"`
	UsePolicy   string     `json:"use_policy"`
	MaximumUses int        `json:"maximum_uses"`
	GrantedAt   time.Time  `json:"granted_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	RevokedBy   *uuid.UUID `json:"revoked_by,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
}

type Approvals struct {
	DB *sql.DB
}

const approvalRead = `SELECT b.id,b.intent_id,b.approver_id,b.terms_digest,b.granted_at,b.expires_at,r.revoked_by,r.revoked_at,b.maximum_uses,
	CASE WHEN r.approval_id IS NOT NULL THEN 'revoked'
	     WHEN clock_timestamp() >= b.expires_at THEN 'expired' ELSE 'granted' END
	FROM at_approval_bindings b
	JOIN at_intent_snapshots i ON i.scope_id=b.scope_id AND i.id=b.intent_id
	LEFT JOIN at_approval_revocations r ON r.scope_id=b.scope_id AND r.approval_id=b.id`

func scanApproval(row *sql.Row) (Approval, error) {
	var result Approval
	var digest []byte
	err := row.Scan(&result.ID, &result.IntentID, &result.ApproverID, &digest, &result.GrantedAt, &result.ExpiresAt,
		&result.RevokedBy, &result.RevokedAt, &result.MaximumUses, &result.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if err != nil {
		return Approval{}, err
	}
	result.Digest = "sha256:" + hex.EncodeToString(digest)
	result.UsePolicy = "single_use"
	if result.MaximumUses > 1 {
		result.UsePolicy = "reusable"
	}
	result.GrantedAt = result.GrantedAt.UTC()
	result.ExpiresAt = result.ExpiresAt.UTC()
	if result.RevokedAt != nil {
		utc := result.RevokedAt.UTC()
		result.RevokedAt = &utc
	}
	return result, nil
}

func (store Approvals) Grant(ctx context.Context, p auth.Principal, intentID uuid.UUID, digest, key string) (Approval, bool, error) {
	return store.GrantWithUseLimit(ctx, p, intentID, digest, key, 1)
}

func (store Approvals) GrantWithUseLimit(ctx context.Context, p auth.Principal, intentID uuid.UUID, digest, key string, maximumUses int) (Approval, bool, error) {
	if p.Role != auth.Approver {
		return Approval{}, false, ErrForbidden
	}
	if !reviewDigest.MatchString(digest) {
		return Approval{}, false, ErrApprovalDigest
	}
	if maximumUses < 1 || maximumUses > 25 {
		return Approval{}, false, ErrApprovalConflict
	}

	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return Approval{}, false, err
	}
	defer tx.Rollback()

	keyDigest := sha256.Sum256([]byte(key))
	// Serialize replay keys before locking the session. Revoke uses only the session lock.
	lockKey := "at-approval:" + p.Scope.String() + ":" + p.ID.String() + ":" + hex.EncodeToString(keyDigest[:])
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
		return Approval{}, false, err
	}
	previous, err := scanApproval(tx.QueryRowContext(ctx, approvalRead+`
		WHERE b.scope_id=$1 AND b.approver_id=$2 AND b.create_key_digest=$3`, p.Scope, p.ID, keyDigest[:]))
	if err == nil {
		if previous.IntentID != intentID || previous.Digest != digest || previous.MaximumUses != maximumUses {
			return Approval{}, false, ErrApprovalConflict
		}
		return previous, false, tx.Commit()
	}
	if !errors.Is(err, ErrNotFound) {
		return Approval{}, false, err
	}

	snapshot, _, err := scanSnapshot(tx.QueryRowContext(ctx, `SELECT `+snapshotColumns+`
		FROM at_intent_snapshots WHERE scope_id=$1 AND id=$2`, p.Scope, intentID))
	if err != nil {
		return Approval{}, false, err
	}
	if snapshot.Digest != digest {
		return Approval{}, false, ErrApprovalDigest
	}
	_, active, err := lockIntentSession(ctx, tx, p.Scope, snapshot.SessionID, snapshot.controllerID)
	if err != nil {
		return Approval{}, false, err
	}
	if !active || snapshot.Status == "expired" {
		return Approval{}, false, ErrApprovalInactive
	}
	if err := matchCatalog(ctx, tx, snapshot); err != nil {
		return Approval{}, false, err
	}

	id := uuid.New()
	written, err := tx.ExecContext(ctx, `
		WITH granted AS (SELECT clock_timestamp() AS at)
		INSERT INTO at_approval_bindings (scope_id,id,intent_id,approver_id,terms_digest,create_key_digest,granted_at,expires_at,maximum_uses)
		SELECT i.scope_id,$3,i.id,p.id,i.terms_digest,$5,granted.at,i.expires_at,$6
		FROM at_intent_snapshots i JOIN at_principals p ON p.scope_id=i.scope_id CROSS JOIN granted
		WHERE i.scope_id=$1 AND i.id=$2 AND p.id=$4 AND p.role='approver' AND p.disabled_at IS NULL
		  AND granted.at < i.expires_at AND granted.at < (SELECT expires_at FROM at_sessions WHERE scope_id=i.scope_id AND id=i.session_id)
		ON CONFLICT (scope_id,intent_id) DO NOTHING`, p.Scope, intentID, id, p.ID, keyDigest[:], maximumUses)
	if err != nil {
		return Approval{}, false, err
	}
	rows, err := written.RowsAffected()
	if err != nil {
		return Approval{}, false, err
	}
	if rows == 0 {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM at_approval_bindings WHERE scope_id=$1 AND intent_id=$2)`, p.Scope, intentID).Scan(&exists); err != nil {
			return Approval{}, false, err
		}
		if exists {
			return Approval{}, false, ErrApprovalConflict
		}
		return Approval{}, false, ErrApprovalInactive
	}
	result, err := scanApproval(tx.QueryRowContext(ctx, approvalRead+` WHERE b.scope_id=$1 AND b.id=$2`, p.Scope, id))
	if err != nil {
		return Approval{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Approval{}, false, err
	}
	return result, true, nil
}

func (store Approvals) Get(ctx context.Context, p auth.Principal, intentID, approvalID uuid.UUID) (Approval, error) {
	return scanApproval(store.DB.QueryRowContext(ctx, approvalRead+`
		WHERE b.scope_id=$1 AND b.intent_id=$2 AND b.id=$3 AND (i.controller_id=$4 OR $5)`,
		p.Scope, intentID, approvalID, p.ID, p.Role == auth.Approver || p.Role == auth.Auditor))
}

func (store Approvals) Revoke(ctx context.Context, p auth.Principal, intentID, approvalID uuid.UUID) (Approval, error) {
	if p.Role != auth.Approver {
		return Approval{}, ErrForbidden
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return Approval{}, err
	}
	defer tx.Rollback()

	var session, controller uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT i.session_id,i.controller_id
		FROM at_approval_bindings b JOIN at_intent_snapshots i ON i.scope_id=b.scope_id AND i.id=b.intent_id
		WHERE b.scope_id=$1 AND b.intent_id=$2 AND b.id=$3`, p.Scope, intentID, approvalID).Scan(&session, &controller)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if err != nil {
		return Approval{}, err
	}
	if _, _, err := lockIntentSession(ctx, tx, p.Scope, session, controller); err != nil {
		return Approval{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO at_approval_revocations(scope_id,approval_id,revoked_by,revoked_at)
		SELECT b.scope_id,b.id,p.id,GREATEST(clock_timestamp(),b.granted_at)
		FROM at_approval_bindings b JOIN at_principals p ON p.scope_id=b.scope_id
		WHERE b.scope_id=$1 AND b.id=$2 AND p.id=$3 AND p.role='approver' AND p.disabled_at IS NULL
		ON CONFLICT (scope_id,approval_id) DO NOTHING`, p.Scope, approvalID, p.ID); err != nil {
		return Approval{}, err
	}
	result, err := scanApproval(tx.QueryRowContext(ctx, approvalRead+` WHERE b.scope_id=$1 AND b.id=$2`, p.Scope, approvalID))
	if err != nil {
		return Approval{}, err
	}
	if result.RevokedAt == nil {
		return Approval{}, ErrApprovalInactive
	}
	return result, tx.Commit()
}

func matchCatalog(ctx context.Context, tx *sql.Tx, snapshot IntentSnapshot) error {
	request := IntentRequest{MaxTotalMinor: snapshot.MaxTotalMinor, Lines: make([]RequestedLine, 0, len(snapshot.Lines))}
	for _, line := range snapshot.Lines {
		request.Lines = append(request.Lines, RequestedLine{ItemID: line.ItemID, Quantity: line.Quantity})
	}
	priced := snapshot.IntentTerms
	err := priceIntent(ctx, tx, request, &priced)
	if errors.Is(err, ErrCatalog) || errors.Is(err, ErrIntentAmount) {
		return ErrApprovalStale
	}
	if err != nil {
		return err
	}
	if priced.StripeAccount != snapshot.StripeAccount || priced.Currency != snapshot.Currency ||
		priced.AmountMinor != snapshot.AmountMinor || priced.Components != snapshot.Components ||
		!slices.Equal(priced.Lines, snapshot.Lines) {
		return ErrApprovalStale
	}
	return nil
}
