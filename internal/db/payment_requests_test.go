package db

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

type lostPaymentResponse struct {
	*stripe.FakeProvider
	calls atomic.Int32
	hide  atomic.Bool
}

type legacyCheckoutHistory struct {
	*archivedPaymentFixture
	key           string
	mutationCalls atomic.Int32
}

func (p *legacyCheckoutHistory) CreatePayment(context.Context, provider.CreatePaymentRequest) (provider.PaymentSnapshot, error) {
	p.mutationCalls.Add(1)
	return provider.PaymentSnapshot{}, errors.New("unexpected write")
}

func (p *legacyCheckoutHistory) FindPaymentInCreationWindow(context.Context, string, time.Time, time.Time) (provider.PaymentSnapshot, bool, error) {
	return provider.PaymentSnapshot{}, false, errors.New("listing is unavailable")
}

func (p *legacyCheckoutHistory) RetrievePaymentWithRequestKey(_ context.Context, id, key string) (provider.PaymentSnapshot, error) {
	if id != p.current.ProviderID || key != p.key {
		return provider.PaymentSnapshot{}, errors.New("incorrect historical marker")
	}
	return p.current, nil
}

func TestLegacyCheckoutEscalatesAndRecoversFromDelayedSignedEventPostgres(t *testing.T) {
	d, ctx := managedQuoteIntegrationDB(t)
	const merchant, account, payment = "legacy-fixture", "acct_LegacyFixture", "pi_legacy_fixture"
	intent, purchase, key := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if err := d.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
			VALUES (?,'fixture',?,'usd',1500,convert_to('legacy','UTF8'),'APPROVED',clock_timestamp()+interval '1 hour')`, []any{intent, merchant}},
		{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'legacy','pending')`, []any{purchase, intent}},
		{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'unit',1)`, []any{intent}},
	} {
		if err := d.Exec(item.query, item.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	quote, err := d.ApproveQuote(ctx, QuoteApproval{PurchaseID: purchase, RequestKey: key, ItemID: "unit", Quantity: 1, UnitPriceMinor: 1500, ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	hash, err := paymentRequestFingerprint(approvedCreateRequest(quote))
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().UTC().Add(-48 * time.Hour)
	if err := d.Exec(`INSERT INTO payment_requests(request_key,request_fingerprint,first_attempt_at,creation_claimed_at,creation_state)
		VALUES (?,?,?,?,'provider_inconclusive')`, key, hash, created, created).Error; err != nil {
		t.Fatal(err)
	}
	api := &legacyCheckoutHistory{archivedPaymentFixture: &archivedPaymentFixture{account: account, current: provider.PaymentSnapshot{
		ProviderID: payment, AmountMinor: 1500, Currency: "usd", CaptureMethod: "manual", Status: "requires_payment_method", CreatedAt: created}}, key: key}
	const event = "evt_legacy_fixture"
	if _, err := d.ReconcileApprovedCheckoutFromEvent(ctx, api, purchase, event); !errors.Is(err, ErrPaymentOutcomeUnknown) {
		t.Fatalf("missing event should escalate without binding: %v", err)
	}
	envelope := signLifecycleFixture(t, []byte(fmt.Sprintf(`{"id":%q,"object":"event","account":%q,"type":"payment_intent.created","created":%d,"livemode":false,"data":{"object":{"id":%q,"object":"payment_intent","status":"requires_payment_method","amount":1500,"currency":"usd"}}}`,
		event, account, created.Unix(), payment)))
	if err := d.AcceptStripeEvent(ctx, envelope); err != nil {
		t.Fatal(err)
	}
	var recovery sync.WaitGroup
	recovery.Add(2)
	for range 2 {
		go func() {
			defer recovery.Done()
			result, err := d.ReconcileApprovedCheckout(ctx, api, purchase)
			if err != nil || result.ProviderID != payment {
				t.Errorf("parallel historical recovery: %+v %v", result, err)
			}
		}()
	}
	recovery.Wait()
	var counts struct{ Attempts, Escalations int }
	if err := d.Raw(`SELECT (SELECT count(*) FROM payment_attempts WHERE purchase_id=? AND provider_payment_id=?) AS attempts,
		(SELECT count(*) FROM checkout_reconciliation_escalations WHERE request_key=? AND reason='event_binding_unverified') AS escalations`,
		purchase, payment, key).Scan(&counts).Error; err != nil || counts.Attempts != 1 || counts.Escalations != 1 || api.mutationCalls.Load() != 0 {
		t.Fatalf("recovery must preserve one escalation and one binding without a write: %+v, writes=%d, err=%v", counts, api.mutationCalls.Load(), err)
	}
}

func TestCheckoutBindingRecoversEarlyCancellationPostgres(t *testing.T) {
	d, ctx := managedQuoteIntegrationDB(t)
	const merchant, account, item = "early-cancel-fixture", "acct_EarlyCancelFixture", "unit"
	if err := d.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	if err := d.SetInitialInventory(ctx, merchant, item, 0); err != nil {
		t.Fatal(err)
	}
	intent, purchase := uuid.NewString(), uuid.NewString()
	for _, fixture := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
			VALUES (?,'fixture',?,'usd',1500,?,'APPROVED',clock_timestamp()+interval '1 hour')`, []any{intent, merchant, []byte("fixture")}},
		{`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'early-cancel','pending')`, []any{purchase, intent}},
		{`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,?,1)`, []any{intent, item}},
	} {
		if err := d.Exec(fixture.query, fixture.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	quote, err := d.ApproveQuote(ctx, QuoteApproval{PurchaseID: purchase, ItemID: item, Quantity: 1, UnitPriceMinor: 1500,
		RequestKey: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	api := accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_early_cancel_fixture"), account: account}
	// Checkout commits this provider binding independently of the attempt row.
	created, err := d.RequestPayment(ctx, api, approvedCreateRequest(quote))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Exec(`INSERT INTO inventory_reservations(purchase_id,quantity,status,expires_at) VALUES (?,1,'held',?)`, purchase, quote.ExpiresAt).Error; err != nil {
		t.Fatal(err)
	}
	e := provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: created.ProviderID, AccountID: account, Currency: "usd",
		Type: "payment_intent.canceled", PaymentStatus: "canceled", ObjectAmountMinor: 1500, Origin: "stripe_sandbox", TestMode: true,
		VerifiedSignature: true, PayloadDigest: []byte("fixture"), ReceivedAt: time.Now()}
	if err := d.AcceptStripeEvent(ctx, e); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
		t.Fatalf("defer cancellation: %t %v", ok, err)
	}
	var pending struct{ Reason, Reservation string }
	if err := d.Raw(`SELECT i.processing_reason AS reason,r.status AS reservation FROM inbox i
		JOIN provider_events e ON e.id=i.provider_event_id CROSS JOIN inventory_reservations r
		WHERE e.provider_event_id=? AND r.purchase_id=? AND i.processing_state='queued' AND i.classification_retry_at>clock_timestamp()`,
		e.EventID, purchase).Scan(&pending).Error; err != nil || pending.Reason != "checkout_binding_pending" || pending.Reservation != "held" {
		t.Fatalf("early event did not preserve its reservation: %+v %v", pending, err)
	}
	resumed, err := d.RequestApprovedPayment(ctx, api, purchase)
	if err != nil || resumed.ProviderID != created.ProviderID || api.GetPaymentCount() != 1 {
		t.Fatalf("checkout created an extra payment or lost binding: %+v %v", resumed, err)
	}
	if err := d.Exec(`UPDATE inbox SET classification_retry_at=clock_timestamp()-interval '1 second' WHERE processing_reason='checkout_binding_pending'`).Error; err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
		t.Fatalf("recovered worker did not process cancellation: %t %v", ok, err)
	}
	if err := d.AcceptStripeEvent(ctx, e); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessStripeInbox(ctx); ok || err != nil {
		t.Fatalf("duplicate re-applied: %t %v", ok, err)
	}
	var final struct {
		State, Reservation string
		Stock, Receipts    int64
	}
	if err := d.Raw(`SELECT p.state,r.status AS reservation,s.available AS stock,
		(SELECT count(*) FROM business_effects WHERE purchase_id=p.id) AS receipts FROM purchases p
		JOIN inventory_reservations r ON r.purchase_id=p.id CROSS JOIN sandbox_inventory s WHERE p.id=?`, purchase).Scan(&final).Error; err != nil || final.State != "canceled" || final.Reservation != "released" || final.Stock != 1 || final.Receipts != 0 {
		t.Fatalf("cancellation did not recover exactly once: %+v %v", final, err)
	}
}

func TestCheckoutCreationProcessRecoveryPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0006_payment_requests.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0043_guarded_checkout_recovery.sql")
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := d.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil || !strings.HasPrefix(schema, "ig_dbtest_") {
		t.Fatal("isolated process test schema required")
	}
	dsn := cfg.Database.DSN
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("invalid DB test URL")
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	} else {
		dsn += " search_path=" + schema
	}
	for _, phase := range []string{"prepared", "possibly_sent"} {
		t.Run(phase, func(t *testing.T) {
			key := uuid.NewString()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCheckoutCreationChild$")
			child.Env = append(os.Environ(), "INTENTGUARD_DB_DSN="+dsn, "IG_CHECKOUT_CHILD_PHASE="+phase, "IG_CHECKOUT_CHILD_KEY="+key)
			var stopped *exec.ExitError
			if err := child.Run(); !errors.As(err, &stopped) || stopped.ExitCode() != 42 {
				t.Fatalf("checkout child missed boundary: %v", err)
			}
			t.Logf("checkout boundary=%s child_exit=%d", phase, stopped.ExitCode())
			api := stripe.NewFakeProvider("whsec_checkout_process")
			request := provider.CreatePaymentRequest{AmountMinor: 1500, Currency: "usd", IdempotencyKey: key}
			p, err := d.RequestPayment(ctx, api, request)
			if phase == "prepared" {
				if err != nil || p.ProviderID == "" || api.GetPaymentCount() != 1 {
					t.Fatalf("prepared restart failed: %v", err)
				}
			} else if !errors.Is(err, ErrPaymentOutcomeUnknown) || api.GetPaymentCount() != 0 {
				t.Fatalf("possibly sent restart recreated payment: %v", err)
			}
		})
	}
}

func TestCheckoutCreationChild(t *testing.T) {
	phase, key := os.Getenv("IG_CHECKOUT_CHILD_PHASE"), os.Getenv("IG_CHECKOUT_CHILD_KEY")
	if phase == "" || key == "" {
		t.Skip("subprocess fixture")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatal("could not connect child to test database")
	}
	defer d.Close()
	var schema string
	if err := d.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil || !strings.HasPrefix(schema, "ig_dbtest_") {
		t.Fatal("isolated process test schema required")
	}
	_, err = d.requestPayment(context.Background(), stripe.NewFakeProvider("whsec_checkout_process"),
		provider.CreatePaymentRequest{AmountMinor: 1500, Currency: "usd", IdempotencyKey: key}, func(boundary string) {
			if boundary == phase {
				os.Exit(42)
			}
		})
	t.Fatalf("child did not exit at %s: %v", phase, err)
}

func (p *lostPaymentResponse) FindPaymentByRequestKey(ctx context.Context, key string) (provider.PaymentSnapshot, bool, error) {
	if p.hide.Load() {
		return provider.PaymentSnapshot{}, false, nil
	}
	payment, err := p.RetrievePayment(ctx, "pi_fake_"+key)
	return payment, err == nil, err
}

func (p *lostPaymentResponse) CreatePayment(ctx context.Context, r provider.CreatePaymentRequest) (provider.PaymentSnapshot, error) {
	created, err := p.FakeProvider.CreatePayment(ctx, r)
	if err == nil && p.calls.Add(1) == 1 {
		return provider.PaymentSnapshot{}, context.DeadlineExceeded
	}
	return created, err
}

func TestPaymentRequestRetryPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0006_payment_requests.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0043_guarded_checkout_recovery.sql")
	api := &lostPaymentResponse{FakeProvider: stripe.NewFakeProvider("whsec_fixture")}
	request := provider.CreatePaymentRequest{AmountMinor: 2500, Currency: "usd", IdempotencyKey: uuid.NewString()}
	if _, err := d.RequestPayment(ctx, api, request); !errors.Is(err, ErrPaymentOutcomeUnknown) {
		t.Fatalf("expected unknown outcome: %v", err)
	}
	api.hide.Store(true)
	if _, err := d.RequestPayment(ctx, api, request); !errors.Is(err, ErrPaymentOutcomeUnknown) || api.calls.Load() != 1 {
		t.Fatalf("a provider search miss allowed a second create: calls=%d err=%v", api.calls.Load(), err)
	}
	api.hide.Store(false)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, err := d.RequestPayment(ctx, api, request)
			if err != nil || result.ProviderID != "pi_fake_"+request.IdempotencyKey {
				t.Errorf("retry returned the wrong result: %v", err)
			}
		}()
	}
	wg.Wait()
	if api.calls.Load() != 1 || api.GetPaymentCount() != 1 {
		t.Fatalf("create attempts=%d payment objects=%d", api.calls.Load(), api.GetPaymentCount())
	}
	request.AmountMinor++
	if _, err := d.RequestPayment(ctx, api, request); err == nil {
		t.Fatal("accepted changed amount under the same key")
	}
	expired := provider.CreatePaymentRequest{AmountMinor: 2500, Currency: "usd", IdempotencyKey: uuid.NewString()}
	fresh := &lostPaymentResponse{FakeProvider: stripe.NewFakeProvider("whsec_fixture")}
	if _, err := d.RequestPayment(ctx, fresh, expired); !errors.Is(err, ErrPaymentOutcomeUnknown) {
		t.Fatal(err)
	}
	if err := d.Exec("UPDATE payment_requests SET first_attempt_at = now() - interval '24 hours' WHERE request_key = ?", expired.IdempotencyKey).Error; err != nil {
		t.Fatal(err)
	}
	fresh.hide.Store(true)
	if _, err := d.RequestPayment(ctx, fresh, expired); !errors.Is(err, ErrPaymentOutcomeUnknown) || fresh.calls.Load() != 1 {
		t.Fatalf("expired key replayed or unexpected error: %v", err)
	}

}

func TestCheckoutCreationRestartPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0006_payment_requests.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0043_guarded_checkout_recovery.sql")
	api := &lostPaymentResponse{FakeProvider: stripe.NewFakeProvider("whsec_fixture")}
	api.calls.Store(1) // Successful response for this case.
	request := provider.CreatePaymentRequest{AmountMinor: 2500, Currency: "usd", IdempotencyKey: uuid.NewString()}
	fingerprint, err := paymentRequestFingerprint(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Exec(`INSERT INTO payment_requests (request_key,request_fingerprint,first_attempt_at,creation_state)
		VALUES (?,?,clock_timestamp(),'prepared')`, request.IdempotencyKey, fingerprint).Error; err != nil {
		t.Fatal(err)
	}
	first, err := d.RequestPayment(ctx, api, request)
	if err != nil || first.ProviderID == "" {
		t.Fatalf("prepared checkout did not recover: %v", err)
	}
	replayed, err := d.RequestPayment(ctx, api, request)
	if err != nil || replayed.ProviderID != first.ProviderID || api.calls.Load() != 2 {
		t.Fatalf("replay did not retrieve the original object: %v", err)
	}
	request.IdempotencyKey = uuid.NewString()
	fingerprint, err = paymentRequestFingerprint(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Exec(`INSERT INTO payment_requests (request_key,request_fingerprint,first_attempt_at,creation_state,creation_claimed_at)
		VALUES (?,?,clock_timestamp(),'possibly_sent',clock_timestamp())`, request.IdempotencyKey, fingerprint).Error; err != nil {
		t.Fatal(err)
	}
	api.hide.Store(true)
	if _, err := d.RequestPayment(ctx, api, request); !errors.Is(err, ErrPaymentOutcomeUnknown) || api.calls.Load() != 2 {
		t.Fatalf("a possibly sent checkout replayed create: %v", err)
	}
	var state string
	if err := d.Raw("SELECT creation_state FROM payment_requests WHERE request_key=?", request.IdempotencyKey).Scan(&state).Error; err != nil || state != "provider_inconclusive" {
		t.Fatalf("outcome was not persisted: state=%s error=%v", state, err)
	}
	if err := d.Exec("UPDATE payment_requests SET creation_state='prepared',creation_claimed_at=NULL WHERE request_key=?", request.IdempotencyKey).Error; err == nil {
		t.Fatal("possibly sent request can be reset")
	}
}
