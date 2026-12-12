package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/google/uuid"
)

const (
	Controller       = "controller"
	Auditor          = "auditor"
	Approver         = "approver"
	BillingObserver  = "billing_observer"
	DeliveryObserver = "delivery_observer"
)

var ErrUnauthenticated = errors.New("invalid developer credential")

type Principal struct {
	Scope uuid.UUID
	ID    uuid.UUID
	Role  string
}

// TokenDigest accepts a credential encoded as 64 lowercase hex characters.
// Provision credentials from 32 cryptographically random bytes.
func TokenDigest(token string) ([32]byte, error) {
	if len(token) != 64 || token != strings.ToLower(token) {
		return [32]byte{}, ErrUnauthenticated
	}
	decoded, err := hex.DecodeString(token)
	if err != nil {
		return [32]byte{}, ErrUnauthenticated
	}
	return sha256.Sum256(decoded), nil
}

func Authenticate(ctx context.Context, database *sql.DB, header string) (Principal, error) {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return Principal{}, ErrUnauthenticated
	}
	digest, err := TokenDigest(token)
	if err != nil {
		return Principal{}, err
	}
	var p Principal
	err = database.QueryRowContext(ctx, `
		SELECT scope_id, id, role FROM at_principals
		WHERE token_digest = $1 AND disabled_at IS NULL`, digest[:]).Scan(&p.Scope, &p.ID, &p.Role)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrUnauthenticated
	}
	return p, err
}
