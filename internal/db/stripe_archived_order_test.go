package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/trace"
)

type archivedPaymentFixture struct {
	account string
	current provider.PaymentSnapshot
}

type archivedRefundFailureFixture struct {
	*archivedPaymentFixture
	evidence provider.RefundFailureEvidence
}

func (p archivedRefundFailureFixture) RetrieveRefundFailure(context.Context, string) (provider.RefundFailureEvidence, error) {
	return p.evidence, nil
}

func (p archivedRefundFailureFixture) RetrieveRefundBalance(context.Context, string) (provider.RefundBalanceEvidence, error) {
	return provider.RefundBalanceEvidence{}, errors.New("the late refund fixture uses a full capture")
}

func (p *archivedPaymentFixture) AuthenticatedAccount(context.Context) (string, error) {
	return p.account, nil
}
func (p *archivedPaymentFixture) CreatePayment(context.Context, provider.CreatePaymentRequest) (provider.PaymentSnapshot, error) {
	return p.current, nil
}
func (p *archivedPaymentFixture) RetrievePayment(context.Context, string) (provider.PaymentSnapshot, error) {
	return p.current, nil
}
func (p *archivedPaymentFixture) ConfirmTestVisa(ctx context.Context, _, _ string) (provider.PaymentSnapshot, error) {
	if err := provider.CheckMutationGate(ctx); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	p.current.Status = "requires_capture"
	return p.current, nil
}
func (p *archivedPaymentFixture) CaptureTestPayment(ctx context.Context, _, _ string, amount int64) (provider.PaymentSnapshot, error) {
	if err := provider.CheckMutationGate(ctx); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	p.current.Status, p.current.CapturedMinor = "succeeded", amount
	return p.current, nil
}

func TestArchivedStripeLifecycleOrdersPostgres(t *testing.T) {
	for _, scenario := range []struct {
		name, setting string
		kinds         []string
		end           string
	}{
		{"decline_cancel", "INTENTGUARD_ARCHIVED_DECLINE", []string{"payment_intent.payment_failed:requires_payment_method", "payment_intent.canceled:canceled"}, "canceled"},
		{"capture_pending_refund", "INTENTGUARD_ARCHIVED_REFUND", []string{"payment_intent.succeeded:succeeded", "refund.created:pending", "refund.updated:succeeded"}, "refunded"},
		{"capture_late_refund_failure", "INTENTGUARD_ARCHIVED_LATE_REFUND", []string{"payment_intent.succeeded:succeeded", "refund.created:succeeded", "refund.failed:failed"}, "succeeded"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			file := os.Getenv(scenario.setting)
			if file == "" {
				t.Skip("requires a verified encrypted-receipt export")
			}
			body, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var archive []provider.ProviderEvent
			if err := json.Unmarshal(body, &archive); err != nil {
				t.Fatal(err)
			}
			byStage := make(map[string]provider.ProviderEvent)
			for _, event := range archive {
				key := event.Type + ":" + event.PaymentStatus
				if !event.VerifiedSignature || !event.TestMode || event.AccountID == "" || event.PaymentID == "" || len(event.PayloadDigest) != 32 {
					t.Fatal("invalid archived Stripe inputs")
				}
				if prior, ok := byStage[key]; ok && prior.EventID != event.EventID {
					t.Fatalf("ambiguous archived stage %s", key)
				}
				byStage[key] = event
			}
			var inputs []provider.ProviderEvent
			for _, key := range scenario.kinds {
				event, ok := byStage[key]
				if !ok {
					t.Fatalf("missing %s", key)
				}
				inputs = append(inputs, event)
			}
			var failedRefund provider.RefundFailureEvidence
			if scenario.end == "succeeded" {
				body, err := os.ReadFile(os.Getenv("INTENTGUARD_ARCHIVED_LATE_REFUND_BALANCES"))
				if err != nil {
					t.Fatal(err)
				}
				var source struct {
					Payment, Charge, Refund string
					RefundStatus            string `json:"refund_status"`
					Debit, Credit           *provider.SettlementBalance
				}
				if err := json.Unmarshal(body, &source); err != nil || source.RefundStatus != "failed" ||
					source.Payment != inputs[0].PaymentID || source.Refund != inputs[2].ProviderID ||
					source.Charge != inputs[2].ChargeID || source.Debit == nil || source.Credit == nil {
					t.Fatalf("refund balance readback does not match the archived event: %v", err)
				}
				failedRefund = provider.RefundFailureEvidence{RefundID: source.Refund, PaymentID: source.Payment,
					ChargeID: source.Charge, Currency: inputs[2].Currency, Status: source.RefundStatus,
					AmountMinor: inputs[2].ObjectAmountMinor, Debit: source.Debit, Credit: source.Credit}
			}
			orders := [][]int{{0, 1}, {1, 0}}
			if len(inputs) == 3 {
				orders = [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
			}
			for _, order := range orders {
				t.Run(fmt.Sprint(order), func(t *testing.T) {
					d, ctx := managedQuoteIntegrationDB(t)
					const merchant, item = "retained-stripe-fixture", "unit"
					p := &archivedPaymentFixture{account: inputs[0].AccountID, current: provider.PaymentSnapshot{ProviderID: inputs[0].PaymentID,
						Status: "requires_payment_method", CaptureMethod: "manual", Currency: "usd", AmountMinor: 1500}}
					if scenario.end == "succeeded" {
						d.SetStripeRefundClassifier(archivedRefundFailureFixture{archivedPaymentFixture: p, evidence: failedRefund})
					}
					if err := d.ProvisionMerchant(ctx, merchant, p.account); err != nil {
						t.Fatal(err)
					}
					if err := d.SetInitialInventory(ctx, merchant, item, 1); err != nil {
						t.Fatal(err)
					}
					intent, purchase := uuid.NewString(), uuid.NewString()
					for _, row := range []struct {
						sql  string
						args []any
					}{
						{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
						VALUES (?,'archive',?,'usd',1500,?,'APPROVED',clock_timestamp()+interval '1 hour')`, []any{intent, merchant, []byte(purchase)}},
						{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'archive','pending')`, []any{purchase, intent}},
						{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,?,1)`, []any{intent, item}},
					} {
						if err := d.Exec(row.sql, row.args...).Error; err != nil {
							t.Fatal(err)
						}
					}
					if _, err := d.ApproveQuote(ctx, QuoteApproval{PurchaseID: purchase, ItemID: item, Quantity: 1, UnitPriceMinor: 1500, RequestKey: uuid.NewString(), ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
						t.Fatal(err)
					}
					if _, err := d.RequestApprovedPayment(ctx, p, purchase); err != nil {
						t.Fatal(err)
					}
					if _, err := d.DispatchApprovedPayment(ctx, p, purchase, "confirm", 0); err != nil {
						t.Fatal(err)
					}
					if scenario.end != "canceled" {
						if _, err := d.DispatchApprovedPayment(ctx, p, purchase, "capture", 1500); err != nil && !errors.Is(err, ErrPaymentOutcomeUnknown) {
							t.Fatal(err)
						}
					}
					deadline := time.Now().Add(5 * time.Second)
					for _, index := range order {
						event := inputs[index]
						for range 2 {
							if err := d.AcceptStripeEvent(ctx, event); err != nil {
								t.Fatal(err)
							}
						}
						for {
							if time.Now().After(deadline) {
								t.Fatal("five-second replay window exceeded")
							}
							ok, err := d.ProcessStripeInbox(ctx)
							if err != nil {
								t.Fatal(err)
							}
							if !ok {
								break
							}
						}
					}
					q, err := d.ObservePurchaseQuiescence(ctx, purchase)
					var net int64
					if scenario.end == "succeeded" {
						net = 1500
					}
					if err != nil || !q.Satisfied() || q.State != scenario.end || q.NetMinor != net {
						t.Fatalf("archived effect mismatch: %+v %v", q, err)
					}
					var available, duplicates int64
					if err := d.Raw("SELECT available FROM sandbox_inventory WHERE merchant_id=? AND item_id=?", merchant, item).Scan(&available).Error; err != nil {
						t.Fatal(err)
					}
					if err := d.Raw("SELECT sum(duplicate_deliveries) FROM provider_events").Scan(&duplicates).Error; err != nil {
						t.Fatal(err)
					}
					if duplicates != int64(len(inputs)) || (scenario.end == "canceled" && available != 1) ||
						(scenario.end == "refunded" && (available != 0 || q.Receipts != 1 || q.RefundedMinor != 1500)) ||
						(scenario.end == "succeeded" && (available != 0 || q.Receipts != 1 || q.RefundedMinor != 0)) {
						t.Fatalf("archived inventory or replay mismatch: available=%d duplicates=%d", available, duplicates)
					}
					events, err := d.ManagedStripeLifecycleTrace(ctx, purchase)
					if err != nil || trace.VerifyChain(events) != nil || len(invariants.NewLCY01().Check(events, invariants.CheckContext{})) != 0 {
						t.Fatalf("archived lifecycle trace: %v", err)
					}
					t.Logf("original Stripe event sequence %v completed with state=%s net=%d stock=%d duplicate_deliveries=%d", order, q.State, q.NetMinor, available, duplicates)
				})
			}
		})
	}
}
