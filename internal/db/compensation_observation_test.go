package db

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/trace"
)

type falseCompensationAck struct {
	ReferenceCompensation
	calls int
}

func (a *falseCompensationAck) Reverse(context.Context, string, string) error {
	a.calls++
	return nil
}

func TestCompensationIndependentObservationPostgres(t *testing.T) {
	d, ctx := managedQuoteIntegrationDB(t)
	intent, purchase := uuid.NewString(), uuid.NewString()
	key := "reverse-entitlement:" + purchase
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
			VALUES (?,'fixture','merchant','usd',1500,?,'APPROVED',now()+interval '1 hour')`, []any{intent, []byte("fixture")}},
		{"INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'observation','pending')", []any{purchase, intent}},
		{"INSERT INTO reference_external_entitlements(purchase_id) VALUES (?)", []any{purchase}},
		{"INSERT INTO compensation_jobs(effect_key,purchase_id) VALUES (?,?)", []any{key, purchase}},
	} {
		if err := d.Exec(q.sql, q.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	ref := ReferenceCompensation{Database: d}
	adapter := &falseCompensationAck{ReferenceCompensation: ref}
	if ok, err := d.ProcessCompensation(ctx, adapter); !ok || err != nil || adapter.calls != 1 {
		t.Fatalf("false acknowledgment: %v %v", ok, err)
	}
	var disposition struct{ State, RequestDisposition, DestinationDisposition string }
	if err := d.Raw(`SELECT j.state,o.request_disposition,o.destination_disposition FROM compensation_jobs j
		JOIN compensation_observations o USING(effect_key) WHERE j.effect_key=?`, key).Scan(&disposition).Error; err != nil ||
		disposition.State != "queued" || disposition.RequestDisposition != "accepted" || disposition.DestinationDisposition != "not_applied" {
		t.Fatalf("false acknowledgment escaped gate: %+v %v", disposition, err)
	}
	if err := d.Exec("UPDATE compensation_jobs SET state='completed' WHERE effect_key=?", key).Error; err == nil {
		t.Fatal("database accepted unverifiable completion")
	}
	if err := ref.Reverse(ctx, key, purchase); err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("UPDATE compensation_jobs SET next_attempt_at=now() WHERE effect_key=?", key).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessCompensation(ctx, adapter); !ok || err != nil || adapter.calls != 1 {
		t.Fatalf("observation-only recovery resent reversal: %v %v", ok, err)
	}
	events, err := d.CompensationTrace(ctx, purchase)
	if err != nil || len(events) != 2 {
		t.Fatalf("incomplete compensation trace: %v", err)
	}
	if err := trace.VerifyChain(events); err != nil {
		t.Fatal(err)
	}
	if findings := invariants.NewLCY09().Check(events, invariants.CheckContext{}); len(findings) != 0 {
		t.Fatalf("recovered compensation: %+v", findings)
	}
	for _, statement := range []string{
		"UPDATE compensation_jobs SET state='queued' WHERE effect_key=?",
		"UPDATE compensation_jobs SET attempts=attempts+1 WHERE effect_key=?",
		"UPDATE compensation_jobs SET effect_key='rewritten' WHERE effect_key=?",
		"DELETE FROM compensation_jobs WHERE effect_key=?",
	} {
		if err := d.Exec(statement, key).Error; err == nil {
			t.Fatalf("completed compensation allowed rewriting: %s", statement)
		}
	}
	if ok, err := d.ProcessCompensation(ctx, adapter); ok || err != nil || adapter.calls != 1 {
		t.Fatalf("rejected coordinator edits made the destination eligible for another reversal: %t %v", ok, err)
	}
	other := uuid.NewString()
	otherKey := "reverse-entitlement:" + other
	if err := d.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'conflict','pending')", other, intent).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("INSERT INTO compensation_jobs(effect_key,purchase_id) VALUES (?,?)", otherKey, other).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("INSERT INTO reference_compensation_inbox(effect_key,purchase_id) VALUES (?,?)", otherKey, purchase).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := ref.Applied(ctx, otherKey, other); ok || !errors.Is(err, ErrCompensationConflict) {
		t.Fatalf("conflicting binding: %v %v", ok, err)
	}
	if ok, err := d.ProcessCompensation(ctx, adapter); !ok || err != nil || adapter.calls != 1 {
		t.Fatalf("conflicting destination was resent: %v %v", ok, err)
	}
	conflicting, err := d.CompensationTrace(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if findings := invariants.NewLCY09().Check(conflicting, invariants.CheckContext{}); len(findings) != 1 || findings[0].Severity != "error" {
		t.Fatalf("conflict lacked a durable finding: %+v", findings)
	}
	missing := uuid.NewString()
	if err := d.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'missing-job','payment_failed')", missing, intent).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("INSERT INTO reference_external_entitlements(purchase_id) VALUES (?)", missing).Error; err != nil {
		t.Fatal(err)
	}
	events, err = d.CompensationTrace(ctx, missing)
	if err != nil {
		t.Fatal(err)
	}
	if findings := invariants.NewLCY09().Check(events, invariants.CheckContext{}); len(findings) != 1 || findings[0].Severity != "error" {
		t.Fatalf("missing compensation job was not detected: %+v", findings)
	}
	late := uuid.NewString()
	lateKey := "reverse-entitlement:" + late
	if err := d.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'missing-target','payment_failed')", late, intent).Error; err != nil {
		t.Fatal(err)
	}
	if err := ref.Reverse(ctx, lateKey, late); !errors.Is(err, ErrCompensationTargetMissing) {
		t.Fatalf("missing entitlement was acknowledged: %v", err)
	}
	var retained int64
	if err := d.Table("reference_compensation_inbox").Where("effect_key=?", lateKey).Count(&retained).Error; err != nil || retained != 0 {
		t.Fatalf("missing entitlement left a receipt: %d %v", retained, err)
	}
	if err := d.Exec("INSERT INTO reference_external_entitlements(purchase_id) VALUES (?)", late).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ref.Reverse(ctx, lateKey, late); err != nil {
			t.Fatal(err)
		}
	}
	if applied, err := ref.Applied(ctx, lateKey, late); !applied || err != nil {
		t.Fatalf("restored entitlement did not reverse: %t %v", applied, err)
	}
	if err := d.Table("reference_compensation_inbox").Where("effect_key=?", lateKey).Count(&retained).Error; err != nil || retained != 1 {
		t.Fatalf("restored entitlement reversal was duplicated: %d %v", retained, err)
	}
}
