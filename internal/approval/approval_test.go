package approval

import (
	"testing"
	"time"
)

func TestApprovalLifecycle(t *testing.T) {
	a := NewApproval("intent-1", "merchant-1", "usd", 2500, []byte("digest"), 300, true)

	if a.Status != StatusCreated {
		t.Errorf("expected CREATED, got %s", a.Status)
	}

	if err := a.Grant(); err != nil {
		t.Fatal(err)
	}
	if a.Status != StatusGranted {
		t.Errorf("expected GRANTED, got %s", a.Status)
	}

	if err := a.Reserve(); err != nil {
		t.Fatal(err)
	}
	if a.Status != StatusReserved {
		t.Errorf("expected RESERVED, got %s", a.Status)
	}

	if err := a.Consume(); err != nil {
		t.Fatal(err)
	}
	if a.Status != StatusConsumed {
		t.Errorf("expected CONSUMED, got %s", a.Status)
	}

	if a.CanConfirm() {
		t.Error("consumed approval should not be able to confirm")
	}
}

func TestApprovalSingleUseCannotReReserve(t *testing.T) {
	a := NewApproval("intent-1", "merchant-1", "usd", 2500, []byte("digest"), 300, true)
	a.Grant()
	a.Reserve()
	a.Release()

	if err := a.Reserve(); err == nil {
		t.Error("expected error re-reserving single-use approval after release")
	}
}

func TestApprovalRevoke(t *testing.T) {
	a := NewApproval("intent-1", "merchant-1", "usd", 2500, []byte("digest"), 300, true)
	a.Grant()

	if err := a.Revoke(); err != nil {
		t.Fatal(err)
	}
	if a.Status != StatusRevoked {
		t.Errorf("expected REVOKED, got %s", a.Status)
	}

	if err := a.Consume(); err == nil {
		t.Error("expected error consuming revoked approval")
	}
}

func TestApprovalExpiry(t *testing.T) {
	a := NewApproval("intent-1", "merchant-1", "usd", 2500, []byte("digest"), -1, true)
	// Force expiry
	a.ExpiresAt = time.Now().UTC().Add(-time.Second)
	if !a.IsExpired() {
		t.Error("approval should be expired")
	}
}

func TestApprovalConsumeWithoutReserveFails(t *testing.T) {
	a := NewApproval("intent-1", "merchant-1", "usd", 2500, []byte("digest"), 300, true)
	a.Grant()

	if err := a.Consume(); err == nil {
		t.Error("expected error consuming non-reserved approval")
	}
}
