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
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/db"
)

var (
	ErrIntentInput      = errors.New("invalid intent request")
	ErrCatalog          = errors.New("requested catalog items are unavailable")
	ErrIntentAmount     = errors.New("priced cart exceeds the requested ceiling or supported range")
	ErrIntentSession    = errors.New("intent creation requires an active session")
	ErrIntentKey        = errors.New("intent idempotency key already binds a different request")
	errSnapshotMismatch = errors.New("intent snapshot integrity check failed")
)

var catalogID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

type RequestedLine struct {
	ItemID   string `json:"item_id"`
	Quantity int64  `json:"quantity"`
}

type IntentRequest struct {
	SessionID     uuid.UUID       `json:"session_id"`
	MerchantID    string          `json:"merchant_id"`
	MaxTotalMinor int64           `json:"max_total_minor"`
	Lines         []RequestedLine `json:"lines"`
}

type IntentTerms struct {
	Version       int                  `json:"version"`
	ScopeID       uuid.UUID            `json:"scope_id"`
	SessionID     uuid.UUID            `json:"session_id"`
	MerchantID    string               `json:"merchant_id"`
	StripeAccount string               `json:"stripe_account_id"`
	Currency      string               `json:"currency"`
	MaxTotalMinor int64                `json:"max_total_minor"`
	AmountMinor   int64                `json:"amount_minor"`
	Components    db.PayableComponents `json:"components"`
	Lines         []db.QuoteLine       `json:"lines"`
	ExpiresAt     time.Time            `json:"expires_at"`
}

type IntentSnapshot struct {
	IntentTerms
	ID     uuid.UUID `json:"id"`
	Digest string    `json:"digest"`
	Status string    `json:"status"`

	controllerID uuid.UUID
}

type Intents struct {
	DB *sql.DB
}

func (request IntentRequest) canonical() (IntentRequest, error) {
	if request.SessionID == uuid.Nil || !catalogID.MatchString(request.MerchantID) ||
		request.MaxTotalMinor <= 0 || len(request.Lines) == 0 || len(request.Lines) > 25 {
		return IntentRequest{}, ErrIntentInput
	}
	request.Lines = slices.Clone(request.Lines)
	slices.SortFunc(request.Lines, func(a, b RequestedLine) int { return strings.Compare(a.ItemID, b.ItemID) })
	for i, line := range request.Lines {
		if !catalogID.MatchString(line.ItemID) || line.Quantity <= 0 ||
			(i > 0 && line.ItemID == request.Lines[i-1].ItemID) {
			return IntentRequest{}, ErrIntentInput
		}
	}
	return request, nil
}

const snapshotColumns = `scope_id, id, session_id, controller_id, expires_at, request_digest, terms_digest, terms,
	CASE WHEN EXISTS (
		SELECT 1 FROM at_approval_bindings b JOIN at_approval_revocations r
		  ON r.scope_id=b.scope_id AND r.approval_id=b.id
		WHERE b.scope_id=at_intent_snapshots.scope_id AND b.intent_id=at_intent_snapshots.id
	) THEN 'revoked'
	WHEN clock_timestamp() >= expires_at THEN 'expired'
	WHEN EXISTS (
		SELECT 1 FROM at_approval_bindings b
		WHERE b.scope_id=at_intent_snapshots.scope_id AND b.intent_id=at_intent_snapshots.id
	) THEN 'approved'
	ELSE 'pending_approval' END`

func scanSnapshot(row *sql.Row) (IntentSnapshot, []byte, error) {
	var scope, session uuid.UUID
	var expires time.Time
	var requestDigest, termsDigest, raw []byte
	var snapshot IntentSnapshot
	err := row.Scan(&scope, &snapshot.ID, &session, &snapshot.controllerID, &expires, &requestDigest, &termsDigest, &raw, &snapshot.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return IntentSnapshot{}, nil, ErrNotFound
	}
	if err != nil {
		return IntentSnapshot{}, nil, err
	}
	if err := json.Unmarshal(raw, &snapshot.IntentTerms); err != nil {
		return IntentSnapshot{}, nil, errSnapshotMismatch
	}
	snapshot.ExpiresAt = snapshot.ExpiresAt.UTC()
	canonical, err := json.Marshal(snapshot.IntentTerms)
	if err != nil {
		return IntentSnapshot{}, nil, err
	}
	expected := sha256.Sum256(canonical)
	if snapshot.Version != 1 || snapshot.ScopeID != scope || snapshot.SessionID != session ||
		!snapshot.ExpiresAt.Equal(expires) || !bytes.Equal(expected[:], termsDigest) {
		return IntentSnapshot{}, nil, errSnapshotMismatch
	}
	snapshot.Digest = "sha256:" + hex.EncodeToString(termsDigest)
	return snapshot, requestDigest, nil
}

func (store Intents) Create(ctx context.Context, principal auth.Principal, request IntentRequest, key string) (IntentSnapshot, bool, error) {
	if principal.Role != auth.Controller {
		return IntentSnapshot{}, false, ErrForbidden
	}
	request, err := request.canonical()
	if err != nil {
		return IntentSnapshot{}, false, err
	}
	rawRequest, err := json.Marshal(request)
	if err != nil {
		return IntentSnapshot{}, false, err
	}
	requestDigest := sha256.Sum256(rawRequest)
	keyDigest := sha256.Sum256([]byte(key))
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return IntentSnapshot{}, false, err
	}
	defer tx.Rollback()

	// Take the replay lock before locking any session so changed requests
	// under the same key have one winner even across different sessions.
	lockKey := "at-intent:" + principal.Scope.String() + ":" + principal.ID.String() + ":" + hex.EncodeToString(keyDigest[:])
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lockKey); err != nil {
		return IntentSnapshot{}, false, err
	}
	previous, previousDigest, err := scanSnapshot(tx.QueryRowContext(ctx, `SELECT `+snapshotColumns+`
		FROM at_intent_snapshots WHERE scope_id=$1 AND controller_id=$2 AND create_key_digest=$3`,
		principal.Scope, principal.ID, keyDigest[:]))
	if err == nil {
		if !bytes.Equal(previousDigest, requestDigest[:]) {
			return IntentSnapshot{}, false, ErrIntentKey
		}
		return previous, false, tx.Commit()
	}
	if !errors.Is(err, ErrNotFound) {
		return IntentSnapshot{}, false, err
	}

	expires, active, err := lockIntentSession(ctx, tx, principal.Scope, request.SessionID, principal.ID)
	if err != nil {
		return IntentSnapshot{}, false, err
	}
	if !active {
		return IntentSnapshot{}, false, ErrIntentSession
	}

	terms := IntentTerms{
		Version: 1, ScopeID: principal.Scope, SessionID: request.SessionID,
		MerchantID: request.MerchantID, MaxTotalMinor: request.MaxTotalMinor, ExpiresAt: expires.UTC(),
	}
	if err := priceIntent(ctx, tx, request, &terms); err != nil {
		return IntentSnapshot{}, false, err
	}
	canonical, err := json.Marshal(terms)
	if err != nil {
		return IntentSnapshot{}, false, err
	}
	termsDigest := sha256.Sum256(canonical)
	snapshot, _, err := scanSnapshot(tx.QueryRowContext(ctx, `
		INSERT INTO at_intent_snapshots (scope_id,id,session_id,controller_id,create_key_digest,request_digest,terms_digest,terms,expires_at)
		SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9 WHERE $9::timestamptz > clock_timestamp()
		RETURNING `+snapshotColumns, principal.Scope, uuid.New(), terms.SessionID, principal.ID,
		keyDigest[:], requestDigest[:], termsDigest[:], canonical, terms.ExpiresAt))
	if errors.Is(err, ErrNotFound) {
		return IntentSnapshot{}, false, ErrIntentSession
	}
	if err != nil {
		return IntentSnapshot{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return IntentSnapshot{}, false, err
	}
	return snapshot, true, nil
}

func (store Intents) Get(ctx context.Context, principal auth.Principal, id uuid.UUID) (IntentSnapshot, error) {
	snapshot, _, err := scanSnapshot(store.DB.QueryRowContext(ctx, `SELECT `+snapshotColumns+`
		FROM at_intent_snapshots WHERE scope_id=$1 AND id=$2 AND (controller_id=$3 OR $4)`,
		principal.Scope, id, principal.ID, principal.Role == auth.Auditor || principal.Role == auth.Approver))
	return snapshot, err
}

func lockIntentSession(ctx context.Context, tx *sql.Tx, scope, session, controller uuid.UUID) (time.Time, bool, error) {
	var expires time.Time
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT s.expires_at,
		s.terminal_state IS NULL AND a.disabled_at IS NULL AND p.disabled_at IS NULL
		AND s.expires_at > clock_timestamp()
		FROM at_sessions s JOIN at_agents a ON a.scope_id=s.scope_id AND a.id=s.agent_id
		JOIN at_principals p ON p.scope_id=s.scope_id AND p.id=s.controller_id
		WHERE s.scope_id=$1 AND s.id=$2 AND s.controller_id=$3 FOR UPDATE OF s`,
		scope, session, controller).Scan(&expires, &active)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return expires.UTC(), active, err
}

func priceIntent(ctx context.Context, tx *sql.Tx, request IntentRequest, terms *IntentTerms) error {
	items := make([]string, 0, len(request.Lines))
	quantities := make(map[string]int64, len(request.Lines))
	for _, line := range request.Lines {
		items = append(items, line.ItemID)
		quantities[line.ItemID] = line.Quantity
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT m.stripe_account_id, m.currency, m.tax_minor, m.shipping_minor, m.fees_minor,
		       p.item_id, p.unit_price_minor
		FROM at_catalog_merchants m JOIN at_catalog_prices p USING (scope_id, merchant_id)
		WHERE m.scope_id=$1 AND m.merchant_id=$2 AND p.item_id=ANY($3::text[])`,
		terms.ScopeID, terms.MerchantID, items)
	if err != nil {
		return err
	}
	defer rows.Close()
	lines := make([]db.QuoteLine, 0, len(request.Lines))
	for rows.Next() {
		var line db.QuoteLine
		if err := rows.Scan(&terms.StripeAccount, &terms.Currency, &terms.Components.TaxMinor, &terms.Components.ShippingMinor,
			&terms.Components.FeesMinor, &line.ItemID, &line.UnitPriceMinor); err != nil {
			return err
		}
		line.Quantity = quantities[line.ItemID]
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(lines) != len(request.Lines) {
		return ErrCatalog
	}
	terms.Lines, terms.AmountMinor, err = db.PriceQuote(lines, terms.Components)
	if err != nil || terms.AmountMinor > terms.MaxTotalMinor {
		return ErrIntentAmount
	}
	return nil
}
