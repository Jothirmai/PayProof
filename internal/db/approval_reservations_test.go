package db

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"intentguard.ai/internal/approval"
	"intentguard.ai/internal/policy"
)

func TestLegacyApprovalNonceReplayPostgres(t *testing.T) {
	d, _ := integrationDB(t, "0001_core.sql", "0006_payment_requests.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0045_legacy_approval_nonce_retention.sql", "0047_legacy_approval_replay_dispositions.sql", "0049_legacy_direct_replay_audit.sql", "0052_legacy_approval_terminal_replay.sql")
	cart := bytes.Repeat([]byte{0x42}, 32)
	first := approval.NewApproval(uuid.NewString(), "merchant", "usd", 2500, cart, 3600, true)
	second := approval.NewApproval(uuid.NewString(), "merchant", "usd", 2500, cart, 3600, true)
	if bytes.Equal(first.NonceDigest, second.NonceDigest) || bytes.Equal(first.NonceDigest, cart) {
		t.Fatal("independent approvals for the same cart must have independent nonces")
	}
	for _, issued := range []*approval.Approval{first, second} {
		if err := d.Exec(`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
			VALUES (?, 'session', 'merchant', 'usd', 2500, ?, 'APPROVED', ?)`, issued.IntentID, cart, issued.ExpiresAt).Error; err != nil {
			t.Fatal(err)
		}
	}
	insert := func(id, intentID string, digest []byte) error {
		return d.Exec(`INSERT INTO approvals(id,intent_id,nonce_digest,status,granted_at)
			VALUES (?, ?, ?, 'GRANTED', now())`, id, intentID, digest).Error
	}
	register := func(id, intentID string, digest []byte) (string, error) {
		var disposition string
		err := d.Raw(`SELECT register_legacy_approval(?,?,?)`, id, intentID, digest).Scan(&disposition).Error
		return disposition, err
	}
	if state, err := register(first.ID, first.IntentID, first.NonceDigest); err != nil || state != "registered" {
		t.Fatalf("register approval: %q %v", state, err)
	}
	if err := d.Exec("UPDATE approvals SET status='REVOKED',revoked_at=now() WHERE id=?", first.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("UPDATE approvals SET nonce_digest=? WHERE id=?", second.NonceDigest, first.ID).Error; err == nil {
		t.Fatal("a revoked approval could change its retained nonce")
	}
	if err := d.Exec("DELETE FROM approvals WHERE id=?", first.ID).Error; err == nil {
		t.Fatal("a revoked approval could erase its retained nonce")
	}
	if err := d.Exec("UPDATE approvals SET status='GRANTED',revoked_at=NULL WHERE id=?", first.ID).Error; err == nil {
		t.Fatal("a revoked nonce could acquire spend authority again")
	}
	if err := d.Exec(`INSERT INTO approvals(id,intent_id,nonce_digest,status,granted_at) VALUES (?,?,?,'GRANTED',now())
		ON CONFLICT (id) DO UPDATE SET status='GRANTED',revoked_at=NULL`, first.ID, first.IntentID, first.NonceDigest).Error; err == nil {
		t.Fatal("an upsert could reactivate a revoked approval")
	}
	var attempts sync.WaitGroup
	for range 8 {
		attempts.Add(1)
		go func() {
			defer attempts.Done()
			var unique interface{ SQLState() string }
			err := insert(uuid.NewString(), second.IntentID, first.NonceDigest)
			if !errors.As(err, &unique) || unique.SQLState() != "23505" {
				t.Errorf("expected concurrent nonce replay to conflict with the original durable claim: %v", err)
			}
			if state, err := register(uuid.NewString(), second.IntentID, first.NonceDigest); err != nil || state != "replay_rejected" {
				t.Errorf("expected audited legacy replay rejection: %q %v", state, err)
			}
		}()
	}
	attempts.Wait()
	var rejected int64
	if err := d.Raw(`SELECT count(*) FROM legacy_approval_replay_dispositions WHERE original_approval_id=? AND rejected_intent_id=? AND rejected_nonce_digest=?`,
		first.ID, second.IntentID, first.NonceDigest).Scan(&rejected).Error; err != nil || rejected != 8 {
		t.Fatalf("legacy rejection dispositions were not durable: %d %v", rejected, err)
	}
	var original string
	if err := d.Raw("SELECT id::text FROM approvals WHERE nonce_digest=?", first.NonceDigest).Scan(&original).Error; err != nil || original != first.ID {
		t.Fatalf("nonce replay changed the original authorization: %q %v", original, err)
	}
	var winners atomic.Int32
	for range 8 {
		attempts.Add(1)
		go func() {
			defer attempts.Done()
			err := insert(uuid.NewString(), second.IntentID, second.NonceDigest)
			if err == nil {
				winners.Add(1)
				return
			}
			var unique interface{ SQLState() string }
			if !errors.As(err, &unique) || unique.SQLState() != "23505" {
				t.Errorf("first-registration race returned an unexpected denial: %v", err)
			}
		}()
	}
	attempts.Wait()
	if winners.Load() != 1 {
		t.Fatalf("fresh nonce registered %d times, want one", winners.Load())
	}
	t.Logf("legacy replay audit: original=%s competing_intent=%s direct_denials=15 audited_registration_denials=8", first.ID, second.IntentID)
}

func TestApprovalReservationPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0001_core.sql", "0003_approval_reservations.sql")
	intentID, approvalID := uuid.NewString(), uuid.NewString()
	cart := []byte(strings.Repeat("c", 32))
	if err := d.Exec(`
        INSERT INTO intents(id, agent_id, merchant_id, currency, max_total_minor, cart_digest, status, expires_at)
        VALUES (?, 'session', 'merchant', 'usd', 3000, ?, 'APPROVED', now() + interval '1 hour')
    `, intentID, cart).Error; err != nil {
		t.Fatal(err)
	}
	defer d.Exec("DELETE FROM intents WHERE id = ?", intentID)
	if err := d.Exec("INSERT INTO approvals(id, intent_id, nonce_digest, status, granted_at) VALUES (?, ?, ?, 'GRANTED', now())",
		approvalID, intentID, []byte(approvalID)).Error; err != nil {
		t.Fatal(err)
	}
	defer d.Exec("DELETE FROM approvals WHERE id = ?", approvalID)
	defer d.Exec("DELETE FROM budgets WHERE intent_id = ?", intentID)
	defer d.Exec("DELETE FROM approval_reservations WHERE approval_id = ?", approvalID)
	proposal := policy.ProposedPayment{
		IntentID: intentID, ApprovalID: approvalID, AgentSessionID: "session", MerchantID: "merchant",
		Currency: "usd", CartDigest: hex.EncodeToString(cart), AmountMinor: 2500,
		RequestKey: uuid.NewString(), LogicalPurchaseID: uuid.NewString(),
	}
	var winners atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := d.ReserveApproval(ctx, proposal)
			if err != nil {
				t.Error(err)
			}
			if ok {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("expected one reservation, got %d", winners.Load())
	}
	for range 2 {
		if ok, err := d.ConsumeApproval(ctx, approvalID, proposal.RequestKey); err != nil || !ok {
			t.Fatalf("consume=%v err=%v", ok, err)
		}
	}
	var budget struct{ ReservedMinor, CommittedMinor int64 }
	if err := d.Table("budgets").Where("intent_id = ?", intentID).Take(&budget).Error; err != nil {
		t.Fatal(err)
	}
	if budget.ReservedMinor != 0 || budget.CommittedMinor != 2500 {
		t.Fatalf("wrong budget: %+v", budget)
	}
}

func TestCumulativeApprovalBudgetPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0001_core.sql", "0003_approval_reservations.sql")
	intent := uuid.NewString()
	cart := bytes.Repeat([]byte{0x33}, 32)
	if err := d.Exec(`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
		VALUES (?,'session','merchant','usd',3000,?,'APPROVED',now()+interval '1 hour')`, intent, cart).Error; err != nil {
		t.Fatal(err)
	}
	proposal := func(amount int64) policy.ProposedPayment {
		t.Helper()
		id := uuid.NewString()
		if err := d.Exec(`INSERT INTO approvals(id,intent_id,nonce_digest,status,granted_at) VALUES (?,?,?,'GRANTED',now())`, id, intent, []byte(id)).Error; err != nil {
			t.Fatal(err)
		}
		return policy.ProposedPayment{IntentID: intent, ApprovalID: id, AgentSessionID: "session", MerchantID: "merchant", Currency: "usd",
			CartDigest: hex.EncodeToString(cart), AmountMinor: amount, RequestKey: uuid.NewString(), LogicalPurchaseID: uuid.NewString()}
	}
	first, second, remainder := proposal(2200), proposal(2200), proposal(800)
	result := make(chan policy.ProposedPayment, 2)
	var wg sync.WaitGroup
	for _, candidate := range []policy.ProposedPayment{first, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if won, err := d.ReserveApproval(ctx, candidate); err != nil {
				t.Error(err)
			} else if won {
				result <- candidate
			}
		}()
	}
	wg.Wait()
	close(result)
	if len(result) != 1 {
		t.Fatalf("cross-approval budget registered %d successful 2200 reservations", len(result))
	}
	winner := <-result
	for range 2 {
		if ok, err := d.ConsumeApproval(ctx, winner.ApprovalID, winner.RequestKey); err != nil || !ok {
			t.Fatalf("consume or replay: %v %v", ok, err)
		}
	}
	if ok, err := d.ReserveApproval(ctx, remainder); err != nil || !ok {
		t.Fatalf("exact budget remainder was rejected: %v %v", ok, err)
	}
	if ok, err := d.ConsumeApproval(ctx, remainder.ApprovalID, remainder.RequestKey); err != nil || !ok {
		t.Fatalf("consume remainder: %v %v", ok, err)
	}
	if ok, err := d.ReserveApproval(ctx, proposal(1)); err != nil || ok {
		t.Fatalf("approved excess after spending the full grant: %v %v", ok, err)
	}
	var budget struct{ ReservedMinor, CommittedMinor int64 }
	if err := d.Table("budgets").Where("intent_id = ?", intent).Take(&budget).Error; err != nil || budget.ReservedMinor != 0 || budget.CommittedMinor != 3000 {
		t.Fatalf("incorrect durable cumulative spend: %+v %v", budget, err)
	}
}
