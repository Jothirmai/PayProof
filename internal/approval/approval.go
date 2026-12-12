package approval

import (
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ApprovalStatus represents the lifecycle state of an approval (B5).
type ApprovalStatus string

const (
	StatusCreated  ApprovalStatus = "CREATED"
	StatusGranted  ApprovalStatus = "GRANTED"
	StatusReserved ApprovalStatus = "RESERVED"
	StatusConsumed ApprovalStatus = "CONSUMED"
	StatusReleased ApprovalStatus = "RELEASED"
	StatusRevoked  ApprovalStatus = "REVOKED"
	StatusExpired  ApprovalStatus = "EXPIRED"
)

// Approval represents an authorization grant for a purchase intent.
type Approval struct {
	ID          string
	IntentID    string
	NonceDigest []byte
	Status      ApprovalStatus
	GrantedAt   time.Time
	ConsumedAt  *time.Time
	RevokedAt   *time.Time
	ExpiresAt   time.Time
	SingleUse   bool
	AmountMinor int64
	Currency    string
	CartDigest  []byte
	MerchantID  string
}

// NewApproval creates a new approval in CREATED state.
func NewApproval(intentID, merchantID, currency string, amountMinor int64, cartDigest []byte, expiresInSeconds int64, singleUse bool) *Approval {
	nonce := uuid.New()
	nonceDigest := sha256.Sum256(nonce[:])
	return &Approval{
		ID:          uuid.New().String(),
		IntentID:    intentID,
		NonceDigest: nonceDigest[:],
		Status:      StatusCreated,
		GrantedAt:   time.Time{},
		ExpiresAt:   time.Now().UTC().Add(time.Duration(expiresInSeconds) * time.Second),
		SingleUse:   singleUse,
		AmountMinor: amountMinor,
		Currency:    currency,
		CartDigest:  cartDigest,
		MerchantID:  merchantID,
	}
}

// Grant transitions CREATED -> GRANTED.
func (a *Approval) Grant() error {
	if a.Status != StatusCreated {
		return fmt.Errorf("cannot grant approval %s in state %s", a.ID, a.Status)
	}
	now := time.Now().UTC()
	a.GrantedAt = now
	a.Status = StatusGranted
	return nil
}

// Reserve transitions GRANTED -> RESERVED (or RELEASED -> GRANTED if reusable).
func (a *Approval) Reserve() error {
	switch a.Status {
	case StatusGranted:
		a.Status = StatusReserved
		return nil
	case StatusReleased:
		if a.SingleUse {
			return fmt.Errorf("cannot re-reserve single-use approval %s", a.ID)
		}
		a.Status = StatusGranted
		return nil
	default:
		return fmt.Errorf("cannot reserve approval %s in state %s", a.ID, a.Status)
	}
}

// Consume transitions RESERVED -> CONSUMED (single-use).
func (a *Approval) Consume() error {
	if a.Status != StatusReserved {
		return fmt.Errorf("cannot consume approval %s in state %s", a.ID, a.Status)
	}
	now := time.Now().UTC()
	a.ConsumedAt = &now
	a.Status = StatusConsumed
	return nil
}

// Release transitions RESERVED -> RELEASED (unknown payment outcome).
func (a *Approval) Release() error {
	if a.Status != StatusReserved {
		return fmt.Errorf("cannot release approval %s in state %s", a.ID, a.Status)
	}
	a.Status = StatusReleased
	return nil
}

// Revoke transitions any non-terminal state -> REVOKED.
func (a *Approval) Revoke() error {
	if a.Status == StatusConsumed || a.Status == StatusRevoked || a.Status == StatusExpired {
		return fmt.Errorf("cannot revoke approval %s in state %s", a.ID, a.Status)
	}
	now := time.Now().UTC()
	a.RevokedAt = &now
	a.Status = StatusRevoked
	return nil
}

// Expire transitions CREATED/GRANTED -> EXPIRED.
func (a *Approval) Expire() error {
	if a.Status == StatusConsumed || a.Status == StatusRevoked || a.Status == StatusExpired {
		return fmt.Errorf("cannot expire approval %s in state %s", a.ID, a.Status)
	}
	a.Status = StatusExpired
	return nil
}

// IsExpired checks wall-clock expiry.
func (a *Approval) IsExpired() bool {
	return time.Now().UTC().After(a.ExpiresAt)
}

// CanConfirm returns true if the approval can authorize a payment.
func (a *Approval) CanConfirm() bool {
	return a.Status == StatusReserved || a.Status == StatusGranted
}

// AllowedTransitions documents the valid state transitions (B5).
var AllowedTransitions = map[ApprovalStatus][]ApprovalStatus{
	StatusCreated:  {StatusGranted, StatusRevoked, StatusExpired},
	StatusGranted:  {StatusReserved, StatusRevoked, StatusExpired},
	StatusReserved: {StatusConsumed, StatusReleased, StatusRevoked},
	StatusReleased: {StatusGranted}, // only if reusable
	StatusConsumed: {},
	StatusRevoked:  {},
	StatusExpired:  {},
}

// UNKNOWN_PAYMENT_OUTCOME: keep reservation until resolved (B5).
const UnknownPaymentOutcomeNote = "UNKNOWN_PAYMENT_OUTCOME: keep reservation until resolved."
