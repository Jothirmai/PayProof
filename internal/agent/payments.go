package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/policy"
	"intentguard.ai/internal/telemetry"
)

var (
	ErrPaymentInput = errors.New("invalid payment proposal")
	ErrPaymentKey   = errors.New("payment request key already binds a different proposal")
	currencyCode    = regexp.MustCompile(`^[a-z]{3}$`)
)

type PaymentProposal struct {
	IntentID          uuid.UUID  `json:"intent_id"`
	ApprovalID        *uuid.UUID `json:"approval_id"`
	SessionID         uuid.UUID  `json:"agent_session_id"`
	MerchantID        string     `json:"merchant_id"`
	CartDigest        string     `json:"cart_digest"`
	AmountMinor       int64      `json:"amount_minor"`
	Currency          string     `json:"currency"`
	LogicalPurchaseID uuid.UUID  `json:"logical_purchase_id"`
}

type PaymentDecision struct {
	ID                *uuid.UUID `json:"id,omitempty"`
	IntentID          uuid.UUID  `json:"intent_id"`
	SessionID         uuid.UUID  `json:"agent_session_id"`
	Decision          string     `json:"decision"`
	Reason            string     `json:"reason"`
	PolicyVersion     string     `json:"policy_version"`
	StripeRequestSent bool       `json:"stripe_request_sent"`
	DecidedAt         *time.Time `json:"decided_at,omitempty"`
	GrantID           *uuid.UUID `json:"grant_id,omitempty"`
	ApprovalID        *uuid.UUID `json:"approval_id,omitempty"`
	LogicalPurchaseID *uuid.UUID `json:"logical_purchase_id,omitempty"`
	ReservedMinor     *int64     `json:"reserved_minor,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
	GrantStatus       *string    `json:"grant_status,omitempty"`
	ReservationState  *string    `json:"reservation_state,omitempty"`
}

type Payments struct {
	DB *sql.DB
}

func (proposal PaymentProposal) valid() bool {
	return proposal.IntentID != uuid.Nil && proposal.SessionID != uuid.Nil && proposal.LogicalPurchaseID != uuid.Nil &&
		(proposal.ApprovalID == nil || *proposal.ApprovalID != uuid.Nil) &&
		proposal.AmountMinor > 0 && currencyCode.MatchString(proposal.Currency) &&
		catalogID.MatchString(proposal.MerchantID) && reviewDigest.MatchString(proposal.CartDigest)
}

func (store Payments) Propose(ctx context.Context, p auth.Principal, proposal PaymentProposal) (PaymentDecision, error) {
	if p.Role != auth.Controller {
		return PaymentDecision{}, ErrForbidden
	}
	if !proposal.valid() {
		return PaymentDecision{}, ErrPaymentInput
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return PaymentDecision{}, err
	}
	defer tx.Rollback()
	decision, _, err := evaluatePayment(ctx, tx, p, proposal)
	return decision, err
}

func (store Payments) Authorize(ctx context.Context, p auth.Principal, proposal PaymentProposal, key string) (PaymentDecision, error) {
	ctx, span := telemetry.Start(ctx, "agenttrust.authorize")
	defer span.End()
	if p.Role != auth.Controller {
		return PaymentDecision{}, ErrForbidden
	}
	if !proposal.valid() {
		return PaymentDecision{}, ErrPaymentInput
	}
	raw, err := json.Marshal(proposal)
	if err != nil {
		return PaymentDecision{}, err
	}
	requestDigest := sha256.Sum256(raw)
	keyDigest := sha256.Sum256([]byte(key))
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return PaymentDecision{}, err
	}
	defer tx.Rollback()
	lockKey := "at-payment:" + p.Scope.String() + ":" + p.ID.String() + ":" + hex.EncodeToString(keyDigest[:])
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
		return PaymentDecision{}, err
	}
	previous, digest, err := scanPayment(tx.QueryRowContext(ctx, paymentRead+`
		WHERE d.scope_id=$1 AND d.controller_id=$2 AND d.request_key_digest=$3`, p.Scope, p.ID, keyDigest[:]))
	if err == nil {
		if !bytes.Equal(requestDigest[:], digest) {
			return PaymentDecision{}, ErrPaymentKey
		}
		return previous, tx.Commit()
	}
	if !errors.Is(err, ErrNotFound) {
		return PaymentDecision{}, err
	}

	decision, deadline, err := evaluatePayment(ctx, tx, p, proposal)
	if err != nil {
		return PaymentDecision{}, err
	}
	id := uuid.New()
	if decision.Decision == "allow" {
		reason, err := reservePayment(ctx, tx, p, proposal, decision, id, keyDigest, requestDigest, deadline)
		if err != nil {
			return PaymentDecision{}, err
		}
		if reason != policy.ReasonOK {
			decision.Decision, decision.Reason = "deny", reason
		}
	}
	if decision.Decision != "allow" {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO at_payment_decisions
			  (scope_id,id,intent_id,session_id,controller_id,request_key_digest,request_digest,decision,reason_code,policy_version,decided_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,clock_timestamp())`, p.Scope, id, decision.IntentID,
			decision.SessionID, p.ID, keyDigest[:], requestDigest[:], decision.Decision, decision.Reason, decision.PolicyVersion)
		if err != nil {
			return PaymentDecision{}, err
		}
	}
	result, _, err := scanPayment(tx.QueryRowContext(ctx, paymentRead+` WHERE d.scope_id=$1 AND d.id=$2`, p.Scope, id))
	if err != nil {
		return PaymentDecision{}, err
	}
	if err := tx.Commit(); err != nil {
		return PaymentDecision{}, err
	}
	return result, nil
}

func evaluatePayment(ctx context.Context, tx *sql.Tx, p auth.Principal, proposal PaymentProposal) (PaymentDecision, time.Time, error) {
	snapshot, _, err := scanSnapshot(tx.QueryRowContext(ctx, `SELECT `+snapshotColumns+`
		FROM at_intent_snapshots WHERE scope_id=$1 AND id=$2 AND controller_id=$3`, p.Scope, proposal.IntentID, p.ID))
	if err != nil {
		return PaymentDecision{}, time.Time{}, err
	}
	result := PaymentDecision{
		IntentID: snapshot.ID, SessionID: snapshot.SessionID, PolicyVersion: policy.PolicyVersion, Decision: "deny",
	}
	if reason := proposedTermsReason(proposal, snapshot); reason != policy.ReasonOK {
		result.Reason = reason
		return result, time.Time{}, nil
	}
	// Approval grant, revocation, session close and payment reservation all take
	// the same session lock. Observe approval state after acquiring it.
	sessionExpires, active, err := lockIntentSession(ctx, tx, p.Scope, snapshot.SessionID, p.ID)
	if err != nil {
		return PaymentDecision{}, time.Time{}, err
	}
	if proposal.ApprovalID == nil {
		if !active {
			result.Reason = policy.ReasonSessionInactive
			return result, time.Time{}, nil
		}
		result.Decision, result.Reason = "required_human_approval", policy.ReasonApprovalMissing
		return result, time.Time{}, nil
	}
	approval, err := scanApproval(tx.QueryRowContext(ctx, approvalRead+`
		WHERE b.scope_id=$1 AND b.intent_id=$2 AND b.id=$3`, p.Scope, snapshot.ID, *proposal.ApprovalID))
	switch {
	case errors.Is(err, ErrNotFound):
		result.Reason = policy.ReasonApprovalMissing
	case err != nil:
		return PaymentDecision{}, time.Time{}, err
	case approval.Status == "revoked":
		result.Reason = policy.ReasonApprovalRevoked
	case approval.Status == "expired":
		result.Reason = policy.ReasonApprovalExpired
	case !active:
		result.Reason = policy.ReasonSessionInactive
	default:
		return evaluateReservation(ctx, tx, p, proposal, result, snapshot, sessionExpires, approval.ExpiresAt)
	}
	return result, time.Time{}, nil
}

func evaluateReservation(ctx context.Context, tx *sql.Tx, p auth.Principal, proposal PaymentProposal, result PaymentDecision,
	snapshot IntentSnapshot, sessionExpires, deadline time.Time) (PaymentDecision, time.Time, error) {
	reason, err := reservationConflict(ctx, tx, p.Scope, *proposal.ApprovalID, proposal.LogicalPurchaseID)
	if err != nil {
		return PaymentDecision{}, time.Time{}, err
	}
	result.Reason = reason
	if reason != policy.ReasonOK {
		return result, time.Time{}, nil
	}
	if err := matchCatalog(ctx, tx, snapshot); err != nil {
		if !errors.Is(err, ErrApprovalStale) {
			return PaymentDecision{}, time.Time{}, err
		}
		result.Reason = policy.ReasonStaleTerms
		return result, time.Time{}, nil
	}
	if sessionExpires.Before(deadline) {
		deadline = sessionExpires
	}
	var beforeDeadline bool
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp() < $1::timestamptz`, deadline).Scan(&beforeDeadline); err != nil {
		return PaymentDecision{}, time.Time{}, err
	}
	if !beforeDeadline {
		result.Reason = policy.ReasonApprovalExpired
		return result, time.Time{}, nil
	}
	var budgetAllows bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE((
		SELECT b.currency=$3 AND $4::numeric + COALESCE((SELECT sum(r.reserved_minor) FROM at_reservation_status r
		  WHERE r.scope_id=b.scope_id AND r.session_id=b.session_id AND r.state IN ('reserved','consumed')),0)<=b.maximum_minor
		FROM at_session_payment_budgets b WHERE b.scope_id=$1 AND b.session_id=$2),true)`,
		p.Scope, result.SessionID, proposal.Currency, proposal.AmountMinor).Scan(&budgetAllows)
	if err != nil {
		return PaymentDecision{}, time.Time{}, err
	}
	if !budgetAllows {
		result.Reason = policy.ReasonCumulativeBudgetExceeded
		return result, time.Time{}, nil
	}
	result.Decision = "allow"
	return result, deadline, nil
}

func proposedTermsReason(proposal PaymentProposal, snapshot IntentSnapshot) string {
	switch {
	case proposal.SessionID != snapshot.SessionID:
		return policy.ReasonSessionMismatch
	case proposal.AmountMinor > snapshot.MaxTotalMinor:
		return policy.ReasonAmountLimitExceeded
	case proposal.MerchantID != snapshot.MerchantID:
		return policy.ReasonMerchantNotAllowed
	case proposal.Currency != snapshot.Currency:
		return policy.ReasonCurrencyMismatch
	case proposal.CartDigest != snapshot.Digest:
		return policy.ReasonCartDigestMismatch
	case proposal.AmountMinor != snapshot.AmountMinor:
		return policy.ReasonAmountMismatch
	default:
		return policy.ReasonOK
	}
}

func reservationConflict(ctx context.Context, tx *sql.Tx, scope, approval, purchase uuid.UUID) (string, error) {
	var approvalUsed, purchaseUsed, withinApprovalBudget bool
	err := tx.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM at_payment_decisions d JOIN at_reservation_status r USING(scope_id,grant_id)
		  WHERE d.scope_id=$1 AND d.approval_id=$2 AND (a.maximum_uses=1 OR r.state<>'released'))>=a.maximum_uses,
		EXISTS (SELECT 1 FROM at_payment_decisions WHERE scope_id=$1 AND logical_purchase_id=$3),
		(i.terms->>'amount_minor')::numeric + COALESCE((SELECT sum(d.reserved_minor) FROM at_payment_decisions d
		  JOIN at_reservation_status r USING(scope_id,grant_id) WHERE d.scope_id=$1 AND d.approval_id=$2 AND r.state<>'released'),0)
		  <=(i.terms->>'max_total_minor')::numeric
		FROM at_approval_bindings a JOIN at_intent_snapshots i ON i.scope_id=a.scope_id AND i.id=a.intent_id
		WHERE a.scope_id=$1 AND a.id=$2`, scope, approval, purchase).Scan(&approvalUsed, &purchaseUsed, &withinApprovalBudget)
	switch {
	case err != nil:
		return "", err
	case approvalUsed:
		return policy.ReasonApprovalAlreadyReserved, nil
	case purchaseUsed:
		return policy.ReasonPurchaseAlreadyReserved, nil
	case !withinApprovalBudget:
		return policy.ReasonCumulativeBudgetExceeded, nil
	default:
		return policy.ReasonOK, nil
	}
}

func reservePayment(ctx context.Context, tx *sql.Tx, p auth.Principal, proposal PaymentProposal, decision PaymentDecision,
	id uuid.UUID, key, request [32]byte, deadline time.Time) (string, error) {
	result, err := tx.ExecContext(ctx, `
		WITH observed AS (SELECT clock_timestamp() AS at)
		INSERT INTO at_payment_decisions
		  (scope_id,id,intent_id,session_id,controller_id,request_key_digest,request_digest,decision,reason_code,policy_version,decided_at,
		   grant_id,approval_id,logical_purchase_id,reserved_minor,expires_at,use_number)
		SELECT i.scope_id,$2,i.id,i.session_id,i.controller_id,$6,$7,'allow','OK',$8,observed.at,
		       $9,$10,$11,(i.terms->>'amount_minor')::bigint,$13,
		       1+COALESCE((SELECT max(d.use_number) FROM at_payment_decisions d WHERE d.scope_id=$1 AND d.approval_id=$10),0)
		FROM at_intent_snapshots i CROSS JOIN observed
		WHERE i.scope_id=$1 AND i.id=$3 AND i.session_id=$4 AND i.controller_id=$5
		  AND (i.terms->>'amount_minor')::bigint=$12 AND observed.at < $13::timestamptz
		ON CONFLICT DO NOTHING`, p.Scope, id, proposal.IntentID, decision.SessionID, p.ID, key[:], request[:],
		decision.PolicyVersion, uuid.New(), *proposal.ApprovalID, proposal.LogicalPurchaseID, proposal.AmountMinor, deadline)
	if err != nil {
		return "", err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if count == 1 {
		return policy.ReasonOK, nil
	}
	reason, err := reservationConflict(ctx, tx, p.Scope, *proposal.ApprovalID, proposal.LogicalPurchaseID)
	if err != nil || reason != policy.ReasonOK {
		return reason, err
	}
	var expired bool
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp() >= $1::timestamptz`, deadline).Scan(&expired); err != nil {
		return "", err
	}
	if expired {
		return policy.ReasonApprovalExpired, nil
	}
	return "", errors.New("payment reservation was not recorded")
}

const paymentRead = `SELECT d.id,d.intent_id,d.session_id,d.decision,d.reason_code,d.policy_version,d.decided_at,
	d.grant_id,d.approval_id,d.logical_purchase_id,d.reserved_minor,d.expires_at,d.request_digest,
	CASE WHEN d.grant_id IS NULL THEN NULL
	     WHEN v.state='consumed' THEN 'consumed'
	     WHEN r.approval_id IS NOT NULL THEN 'revoked'
	     WHEN clock_timestamp() >= d.expires_at THEN 'expired'
	     WHEN s.terminal_state IS NOT NULL OR s.expires_at <= clock_timestamp() OR a.disabled_at IS NOT NULL OR p.disabled_at IS NOT NULL
	       THEN 'session_inactive'
	     ELSE v.state END,v.state
	FROM at_payment_decisions d
	JOIN at_sessions s ON s.scope_id=d.scope_id AND s.id=d.session_id
	JOIN at_agents a ON a.scope_id=s.scope_id AND a.id=s.agent_id
	JOIN at_principals p ON p.scope_id=d.scope_id AND p.id=d.controller_id
	LEFT JOIN at_approval_revocations r ON r.scope_id=d.scope_id AND r.approval_id=d.approval_id
	LEFT JOIN at_reservation_status v ON v.scope_id=d.scope_id AND v.grant_id=d.grant_id`

func scanPayment(row *sql.Row) (PaymentDecision, []byte, error) {
	var result PaymentDecision
	var digest []byte
	err := row.Scan(&result.ID, &result.IntentID, &result.SessionID, &result.Decision, &result.Reason,
		&result.PolicyVersion, &result.DecidedAt, &result.GrantID, &result.ApprovalID,
		&result.LogicalPurchaseID, &result.ReservedMinor, &result.ExpiresAt, &digest, &result.GrantStatus, &result.ReservationState)
	if errors.Is(err, sql.ErrNoRows) {
		return PaymentDecision{}, nil, ErrNotFound
	}
	if err != nil {
		return PaymentDecision{}, nil, err
	}
	decided := result.DecidedAt.UTC()
	result.DecidedAt = &decided
	if result.ExpiresAt != nil {
		expiry := result.ExpiresAt.UTC()
		result.ExpiresAt = &expiry
	}
	return result, digest, nil
}

func (store Payments) Get(ctx context.Context, p auth.Principal, id uuid.UUID) (PaymentDecision, error) {
	result, _, err := scanPayment(store.DB.QueryRowContext(ctx, paymentRead+`
		WHERE d.scope_id=$1 AND d.id=$2 AND (d.controller_id=$3 OR $4)`,
		p.Scope, id, p.ID, p.Role == auth.Approver || p.Role == auth.Auditor))
	return result, err
}
