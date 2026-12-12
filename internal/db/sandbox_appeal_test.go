package db

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/trace"
)

type appealProviderFixture struct {
	*dispatchFixture
	dispute               provider.DisputeSnapshot
	initial, final        int
	beforeGate, afterGate error
}

func (f *appealProviderFixture) ConfirmSandboxFixtureCard(ctx context.Context, id, key, fixture string) (provider.PaymentSnapshot, error) {
	if fixture != "appeal" {
		return provider.PaymentSnapshot{}, ErrQuoteMismatch
	}
	return f.ConfirmTestVisa(ctx, id, key)
}

func (f *appealProviderFixture) RetrieveDispute(context.Context, string) (provider.DisputeSnapshot, error) {
	return f.dispute, nil
}

func (f *appealProviderFixture) SubmitSandboxAppeal(ctx context.Context, id, key, stage string) (string, error) {
	if f.beforeGate != nil {
		return "", f.beforeGate
	}
	_, fields := stripe.SandboxAppealFields(stage)
	if err := provider.CheckMutationRequest(ctx, provider.MutationRequest{Method: http.MethodPost, URL: "https://api.stripe.com/v1/disputes/" + id, IdempotencyKey: key, Form: fields.Encode()}); err != nil {
		return "", err
	}
	if stage == "initial" {
		f.initial++
	} else {
		f.final++
	}
	if f.afterGate != nil {
		return "", f.afterGate
	}
	return f.dispute.Status, nil
}

func TestSandboxAppealStagesPostgres(t *testing.T) {
	t.Run("manual_win", func(t *testing.T) { testSandboxAppealStagesPostgres(t, false, "won") })
	t.Run("automatic_skips_manual_response", func(t *testing.T) { testSandboxAppealStagesPostgres(t, true, "lost") })
}

func testSandboxAppealStagesPostgres(t *testing.T, automatic bool, terminal string) {
	t.Helper()
	d, ctx := managedQuoteIntegrationDB(t)
	const merchant, account, item = "appeal-fixture", "acct_AppealFixture", "admission"
	const charge, dispute = "ch_appeal_fixture", "du_appeal_fixture"
	if err := d.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	if err := d.SetInitialInventory(ctx, merchant, item, 1); err != nil {
		t.Fatal(err)
	}
	intent, purchase := uuid.NewString(), uuid.NewString()
	for _, entry := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
		VALUES (?,'fixture',?,'usd',1500,?,'APPROVED',now()+interval '1 hour')`, []any{intent, merchant, []byte(purchase)}},
		{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'appeal','pending')`, []any{purchase, intent}},
		{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,?,1)`, []any{intent, item}},
	} {
		if err := d.Exec(entry.query, entry.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.ApproveQuote(ctx, QuoteApproval{PurchaseID: purchase, ItemID: item, Quantity: 1, UnitPriceMinor: 1500, RequestKey: strings.ReplaceAll(uuid.NewString(), "-", ""),
		ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := d.SelectSandboxCardFixture(ctx, purchase, "appeal"); err != nil {
		t.Fatal(err)
	}
	if err := d.EnableSandboxBankDebit(ctx, purchase); !errors.Is(err, ErrQuoteMismatch) {
		t.Fatalf("mixed fixture modes: %v", err)
	}
	api := &appealProviderFixture{dispatchFixture: &dispatchFixture{accountFixture: accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_appeal_local"), account: account}, status: "requires_payment_method"}}
	payment, err := d.RequestApprovedPayment(ctx, api, purchase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.DispatchApprovedPayment(ctx, api, purchase, "confirm", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DispatchApprovedPayment(ctx, api, purchase, "capture", 1500); !errors.Is(err, ErrPaymentOutcomeUnknown) || api.captures != 1 {
		t.Fatalf("one captured fixture expected: %v", err)
	}
	api.dispute = provider.DisputeSnapshot{ID: dispute, PaymentID: payment.ProviderID, ChargeID: charge, Currency: "usd", AmountMinor: 1500,
		EvidenceDueAt: time.Now().Add(time.Hour)}
	d.SetStripeDisputeReader(api)
	created := time.Now().Unix() - 12
	process := func(kind, status string, active int64) {
		t.Helper()
		created++
		api.dispute.Status = status
		id, object, received := dispute, "dispute", 0
		if kind == "payment_intent.succeeded" {
			id, object, received = payment.ProviderID, "payment_intent", 1500
		}
		raw := []byte(fmt.Sprintf(`{"id":%q,"account":%q,"object":"event","type":%q,"created":%d,"livemode":false,"data":{"object":{"id":%q,"object":%q,"status":%q,"amount":1500,"amount_received":%d,"currency":"usd","charge":%q,"latest_charge":%q,"payment_intent":%q}}}`, "evt_"+uuid.NewString(), account, kind, created, id, object, status, received, charge, charge, payment.ProviderID))
		event := signLifecycleFixture(t, raw)
		for range 2 {
			if err := d.AcceptStripeEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
			if _, err := d.ProcessStripeInbox(ctx); err != nil {
				t.Fatal(err)
			}
		}
		var got int64
		if err := d.Table("active_local_entitlements").Where("purchase_id=?", purchase).Count(&got).Error; err != nil || got != active {
			t.Fatalf("%s active grants=%d, want %d: %v", status, got, active, err)
		}
	}
	process("payment_intent.succeeded", "succeeded", 1)
	process("charge.dispute.created", "needs_response", 0)
	if !automatic {
		due := api.dispute.EvidenceDueAt
		api.dispute.EvidenceDueAt = time.Now().Add(-time.Minute)
		if _, err := d.SubmitSandboxAppeal(ctx, api, purchase, dispute, "initial"); !errors.Is(err, ErrQuoteMismatch) || api.initial != 0 {
			t.Fatalf("expired initial evidence gate: %v, writes=%d", err, api.initial)
		}
		api.dispute.EvidenceDueAt = due
		crash := errors.New("fixture interrupted before transport gate")
		api.beforeGate = crash
		if _, err := d.SubmitSandboxAppeal(ctx, api, purchase, dispute, "initial"); !errors.Is(err, crash) || api.initial != 0 {
			t.Fatalf("pre-gate interruption: %v, writes=%d", err, api.initial)
		}
		api.beforeGate = nil
		for _, step := range []struct {
			stage string
			want  bool
		}{{"final", false}, {"initial", true}, {"initial", false}} {
			if _, err := d.SubmitSandboxAppeal(ctx, api, purchase, dispute, step.stage); (err == nil) != step.want {
				t.Fatalf("stage %s success=%t: %v", step.stage, step.want, err)
			}
		}
	}
	process("charge.dispute.updated", "under_review", 0)
	if !automatic {
		process("charge.dispute.updated", "appeal_needs_response", 0)
		due := api.dispute.EvidenceDueAt
		api.dispute.EvidenceDueAt = time.Time{}
		if _, err := d.SubmitSandboxAppeal(ctx, api, purchase, dispute, "final"); !errors.Is(err, ErrQuoteMismatch) || api.final != 0 {
			t.Fatalf("missing appeal deadline: %v, writes=%d", err, api.final)
		}
		api.dispute.EvidenceDueAt = due
		lostResponse := errors.New("fixture lost response after durable gate")
		api.afterGate = lostResponse
		if _, err := d.SubmitSandboxAppeal(ctx, api, purchase, dispute, "final"); !errors.Is(err, lostResponse) || api.final != 1 {
			t.Fatalf("post-gate interruption: %v, writes=%d", err, api.final)
		}
		api.afterGate = nil
		cfg := &config.Config{}
		cfg.Database.DSN = d.Dialector.(*postgres.Dialector).DSN
		restarted, err := New(cfg)
		if err != nil {
			t.Fatal("could not reconnect to the appeal fixture")
		}
		t.Cleanup(func() { restarted.Close() })
		if _, err := restarted.SubmitSandboxAppeal(ctx, api, purchase, dispute, "final"); !errors.Is(err, ErrPaymentOutcomeUnknown) || api.final != 1 {
			t.Fatalf("durable gate permitted duplicate evidence: %v, writes=%d", err, api.final)
		}
	}
	process("charge.dispute.updated", "appeal_under_review", 0)
	if observed, err := d.ObservePurchaseQuiescence(ctx, purchase); err != nil || observed.OpenDisputes != 1 || observed.Satisfied() {
		t.Fatalf("open appeal qualified as quiescent: %+v %v", observed, err)
	}
	if automatic {
		if _, err := d.SubmitSandboxAppeal(ctx, api, purchase, dispute, "final"); !errors.Is(err, ErrQuoteMismatch) {
			t.Fatalf("automatic appeal accepted a second submission: %v", err)
		}
	}
	var activeAfter int64
	if terminal == "won" {
		activeAfter = 1
	}
	process("charge.dispute.closed", terminal, activeAfter)
	if state, err := d.ObservePurchaseQuiescence(ctx, purchase); err != nil || state.State != "succeeded" || state.OpenDisputes != 0 {
		t.Fatalf("terminal appeal regressed the underlying payment: %+v %v", state, err)
	}
	wantGates, wantSubmissions := int64(2), 1
	if automatic {
		wantGates, wantSubmissions = 0, 0
	}
	var gates int64
	if err := d.Table("managed_sandbox_appeal_gates").Where("purchase_id=? AND dispute_id=?", purchase, dispute).Count(&gates).Error; err != nil || gates != wantGates || api.initial != wantSubmissions || api.final != wantSubmissions {
		t.Fatalf("appeal gates=%d initial=%d final=%d err=%v", gates, api.initial, api.final, err)
	}
	traceEvents, err := d.ManagedStripeLifecycleTrace(ctx, purchase)
	if err != nil || trace.VerifyChain(traceEvents) != nil || len(invariants.NewLCY06().Check(traceEvents, invariants.CheckContext{})) != 0 {
		t.Fatalf("LCY-06 trace: %v", err)
	}
	if automatic {
		return
	}
	t.Run("full_refund_failure_restores_local_access", func(t *testing.T) {
		const refund = "re_full_late_failure"
		d.SetStripeRefundClassifier(refundFailureFixture{refundBalanceFixture: &refundBalanceFixture{account: account},
			evidence: provider.RefundFailureEvidence{RefundID: refund, PaymentID: payment.ProviderID, ChargeID: charge, Currency: "usd", Status: "failed", AmountMinor: 1500,
				Debit:  &provider.SettlementBalance{ID: "txn_full_debit", Source: refund, Category: "refund", Amount: -1500, Currency: "usd", Status: "available"},
				Credit: &provider.SettlementBalance{ID: "txn_full_credit", Source: refund, Type: "refund_failure", Amount: 1500, Currency: "usd", Status: "available"}}})
		send := func(kind, status string) provider.ProviderEvent {
			t.Helper()
			raw := []byte(fmt.Sprintf(`{"id":%q,"object":"event","account":%q,"type":%q,"created":%d,"livemode":false,"data":{"object":{"id":%q,"object":"refund","status":%q,"amount":1500,"currency":"usd","charge":%q,"payment_intent":%q}}}`,
				"evt_"+uuid.NewString(), account, kind, time.Now().Unix(), refund, status, charge, payment.ProviderID))
			event := signLifecycleFixture(t, raw)
			if err := d.AcceptStripeEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
			return event
		}
		apply := func() {
			t.Helper()
			if ok, err := d.ProcessStripeInbox(ctx); err != nil || !ok {
				t.Fatalf("refund inbox: %t %v", ok, err)
			}
		}
		send("refund.created", "succeeded")
		apply()
		if err := d.Exec("UPDATE purchases SET state='succeeded' WHERE id=?", purchase).Error; err == nil {
			t.Fatal("unauthenticated terminal refund regression was accepted")
		}
		failure := send("refund.failed", "failed")
		interrupted := errors.New("rollback before corrective commit")
		if _, err := d.processStripeInbox(ctx, func(phase string) error {
			if phase == "before_commit" {
				return interrupted
			}
			return nil
		}); !errors.Is(err, interrupted) {
			t.Fatalf("failure rollback: %v", err)
		}
		before, err := d.ObservePurchaseQuiescence(ctx, purchase)
		if err != nil || before.State != "refunded" || before.NetMinor != 0 {
			t.Fatalf("failed correction escaped rollback: %+v %v", before, err)
		}
		apply()
		if err := d.AcceptStripeEvent(ctx, failure); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); ok || err != nil {
			t.Fatalf("replay produced work: %t %v", ok, err)
		}
		after, err := d.ObservePurchaseQuiescence(ctx, purchase)
		if err != nil || !after.Satisfied() || after.State != "succeeded" || after.RefundedMinor != 0 || after.NetMinor != 1500 {
			t.Fatalf("incorrect correction: %+v %v", after, err)
		}
		var active, credits int64
		if err := d.Table("active_local_entitlements").Where("purchase_id=?", purchase).Count(&active).Error; err != nil || active != 1 {
			t.Fatalf("existing entitlement not restored: %d %v", active, err)
		}
		if err := d.Table("ledger_entries").Where("purchase_id=? AND source_ref=? AND entry_type='refund_failure'", purchase, refund).Count(&credits).Error; err != nil || credits != 1 {
			t.Fatalf("corrective posting count: %d %v", credits, err)
		}
		observed, err := d.ReconcileCapturedPurchase(ctx, captureEvidenceFixture{account: account, charge: provider.CapturedCharge{ID: charge, Currency: "usd", CapturedMinor: 1500}}, purchase)
		if err != nil || observed.Status != "matched" || observed.LocalNetMinor != 1500 {
			t.Fatalf("corrective ledger readback: %+v %v", observed, err)
		}
	})
}
