package db

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/trace"
)

type accountFixture struct {
	*stripe.FakeProvider
	account string
}

func (a accountFixture) AuthenticatedAccount(context.Context) (string, error) { return a.account, nil }

type dispatchFixture struct {
	accountFixture
	mu                 sync.Mutex
	status             string
	confirms, captures int
	capturedMinor      int64
}

func (d *dispatchFixture) RetrievePayment(ctx context.Context, id string) (provider.PaymentSnapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, err := d.FakeProvider.RetrievePayment(ctx, id)
	p.Status = d.status
	p.CaptureMethod = "manual"
	if d.status == "succeeded" {
		p.CapturedMinor = d.capturedMinor
	}
	return p, err
}
func (d *dispatchFixture) ConfirmTestVisa(ctx context.Context, id, key string) (provider.PaymentSnapshot, error) {
	if err := provider.CheckMutationGate(ctx); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.confirms++
	d.status = "requires_capture"
	p, err := d.FakeProvider.RetrievePayment(ctx, id)
	p.Status = d.status
	p.CaptureMethod = "manual"
	return p, err
}
func (d *dispatchFixture) CaptureTestPayment(ctx context.Context, id, key string, amount int64) (provider.PaymentSnapshot, error) {
	if err := provider.CheckMutationGate(ctx); err != nil {
		return provider.PaymentSnapshot{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.captures++
	d.capturedMinor = amount
	d.status = "succeeded"
	// Provider committed but the application lost the HTTP response.
	return provider.PaymentSnapshot{}, context.DeadlineExceeded
}

func TestTrustedQuoteCheckoutPostgres(t *testing.T) {
	t.Run("capture_refund_and_dispute", func(t *testing.T) { verifyTrustedQuoteCheckout(t, "full") })
	t.Run("async_failure_compensation", func(t *testing.T) { verifyTrustedQuoteCheckout(t, "failure") })
	t.Run("partial_capture_and_refund", func(t *testing.T) { verifyTrustedQuoteCheckout(t, "partial") })
	t.Run("expired_inventory_reconciliation", func(t *testing.T) { verifyTrustedQuoteCheckout(t, "expiry") })
	t.Run("quarantined_capture_recovery", func(t *testing.T) { verifyTrustedQuoteCheckout(t, "recovery") })
	t.Run("amount_ceiling_with_components", func(t *testing.T) { verifyTrustedQuoteCheckout(t, "components") })
}

func managedQuoteIntegrationDB(t *testing.T) (*DB, context.Context) {
	t.Helper()
	return integrationDB(t, "0001_core.sql", "0004_stripe_inbox_processing.sql", "0005_stripe_lifecycle.sql", "0006_payment_requests.sql", "0007_inbox_diagnostics.sql", "0008_stripe_account_binding.sql", "0009_trusted_quotes.sql", "0010_authorized_payment_effects.sql", "0011_replay_compensation_disputes.sql", "0012_capture_allocation.sql", "0013_provider_reconciliation.sql", "0014_quote_cart_lines.sql", "0015_stripe_delivery_conflicts.sql", "0016_dispute_balance_evidence.sql", "0017_external_fulfillment.sql", "0018_external_fulfillment_observations.sql", "0019_external_fulfillment_recovery.sql", "0020_stripe_duplicate_delivery_count.sql", "0021_reusable_grants.sql", "0022_stripe_capture_recoveries.sql", "0023_approved_merchant_identity.sql", "0024_approved_payable_components.sql", "0025_approved_cart_seals.sql", "0026_intent_product_limits.sql", "0027_stripe_refund_balance_evidence.sql", "0028_approval_dispatch_expiry.sql", "0029_single_use_capture_consumption.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0032_stripe_lifecycle_evidence.sql", "0033_managed_authorization_evidence.sql", "0034_stripe_transition_causality.sql", "0035_dispatch_transport_provenance.sql", "0036_inventory_cancellation_observation.sql", "0037_compensation_observations.sql", "0038_provisional_grant_authorizations.sql", "0039_fulfillment_authorizations.sql", "0040_checkout_wire_provenance.sql", "0041_stripe_lifecycle_transition_guards.sql", "0042_provider_quiescence_evidence.sql", "0043_guarded_checkout_recovery.sql", "0044_provisional_failure_observations.sql", "0046_stripe_snapshot_redelivery.sql", "0048_dispute_order_observations.sql", "0050_dispute_terminal_observations.sql", "0051_compensation_retained_completion.sql", "0053_checkout_replay_gate.sql", "0054_refund_failure_reconciliation.sql", "0055_sandbox_debit_provisional_mode.sql", "0056_sandbox_card_fixtures.sql", "0057_sandbox_appeal_gates.sql", "0058_external_refund_restoration.sql", "0059_sandbox_late_refund_fixture.sql", "0060_checkout_escalation.sql")
}

func TestManagedReusableGrantPostgres(t *testing.T) {
	d, ctx := managedQuoteIntegrationDB(t)
	const merchant, account = "grant-shop", "acct_grant"
	if err := d.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	grant := ReusableGrant{ID: uuid.NewString(), MerchantID: merchant, Currency: "usd", CeilingMinor: 3000, ExpiresAt: time.Now().Add(time.Hour)}
	if err := d.IssueReusableGrant(ctx, grant); err != nil {
		t.Fatal(err)
	}
	create := func(amount int64) QuoteApproval {
		t.Helper()
		intent, purchase := uuid.NewString(), uuid.NewString()
		if err := d.Exec(`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
			VALUES (?,'agent',?,'usd',?,?, 'APPROVED', now()+interval '1 hour')`, intent, merchant, amount, []byte("grant")).Error; err != nil {
			t.Fatal(err)
		}
		if err := d.Exec(`INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'grant','pending')`, purchase, intent).Error; err != nil {
			t.Fatal(err)
		}
		if err := d.Exec(`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'service',1)`, intent).Error; err != nil {
			t.Fatal(err)
		}
		return QuoteApproval{GrantID: grant.ID, PurchaseID: purchase, ItemID: "service", Quantity: 1, UnitPriceMinor: amount, RequestKey: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Minute)}
	}
	results := make(chan QuoteApproval, 2)
	var group sync.WaitGroup
	for _, input := range []QuoteApproval{create(2200), create(2200)} {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := d.ApproveQuote(ctx, input); err == nil {
				results <- input
			} else if !errors.Is(err, ErrQuoteMismatch) {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if len(results) != 1 {
		t.Fatalf("expected one competing quote to win, got %d", len(results))
	}
	winner, remainder := <-results, create(800)
	if _, err := d.ApproveQuote(ctx, remainder); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ApproveQuote(ctx, create(1)); !errors.Is(err, ErrQuoteMismatch) {
		t.Fatalf("overflow reached managed approval: %v", err)
	}
	api := accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_grant_fixture"), account: account}
	type checkoutCompletion struct {
		once  sync.Once
		ready chan struct{}
	}
	checkouts := map[string]*checkoutCompletion{
		winner.PurchaseID:    {ready: make(chan struct{})},
		remainder.PurchaseID: {ready: make(chan struct{})},
	}
	for _, input := range []QuoteApproval{winner, remainder, winner, remainder} {
		group.Add(1)
		go func() {
			defer group.Done()
			completion := checkouts[input.PurchaseID]
			outcome, err := d.RequestApprovedPayment(ctx, api, input.PurchaseID)
			if errors.Is(err, ErrPaymentOutcomeUnknown) {
				select {
				case <-completion.ready:
					outcome, err = d.RequestApprovedPayment(ctx, api, input.PurchaseID)
				case <-ctx.Done():
					t.Errorf("initial grant checkout did not settle: %v", ctx.Err())
					return
				}
			}
			if err != nil || outcome.AmountMinor != input.UnitPriceMinor {
				t.Errorf("managed checkout replay or amount mismatch: %v", err)
			} else {
				completion.once.Do(func() { close(completion.ready) })
			}
		}()
	}
	group.Wait()
	var reserved int64
	if err := d.Raw("SELECT reserved_minor FROM reusable_payment_grants WHERE id=?", grant.ID).Scan(&reserved).Error; err != nil || reserved != 3000 || api.GetPaymentCount() != 2 {
		t.Fatalf("reservation or checkout duplication: %d reserved, %d provider objects, %v", reserved, api.GetPaymentCount(), err)
	}
	if err := d.SetInitialInventory(ctx, merchant, "service", 2); err != nil {
		t.Fatal(err)
	}
	for _, quote := range []QuoteApproval{winner, remainder} {
		payment, err := d.RequestApprovedPayment(ctx, api, quote.PurchaseID)
		if err != nil {
			t.Fatal(err)
		}
		dispatch := &dispatchFixture{accountFixture: api, status: "requires_payment_method"}
		if _, err := d.DispatchApprovedPayment(ctx, dispatch, quote.PurchaseID, "confirm", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := d.DispatchApprovedPayment(ctx, dispatch, quote.PurchaseID, "capture", quote.UnitPriceMinor); !errors.Is(err, ErrPaymentOutcomeUnknown) {
			t.Fatalf("capture fixture must lose its response after committing: %v", err)
		}
		if recovered, err := d.DispatchApprovedPayment(ctx, dispatch, quote.PurchaseID, "capture", quote.UnitPriceMinor); err != nil || recovered.CapturedMinor != quote.UnitPriceMinor || dispatch.captures != 1 {
			t.Fatalf("wrong provider capture recovery: %+v %v", recovered, err)
		}
		digest := sha256.Sum256([]byte(payment.ProviderID))
		event := provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment.ProviderID,
			ChargeID: "ch_" + quote.PurchaseID,
			Type:     "payment_intent.succeeded", PaymentStatus: "succeeded", AmountReceivedMinor: quote.UnitPriceMinor,
			AccountID: account, Currency: "usd", Origin: "stripe_sandbox", TestMode: true,
			VerifiedSignature: true, PayloadDigest: digest[:], ReceivedAt: time.Now()}
		for attempt := range 2 {
			if err := d.AcceptStripeEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
			if processed, err := d.ProcessStripeInbox(ctx); err != nil || processed != (attempt == 0) {
				t.Fatalf("grant capture application or deduplication: %v %v", processed, err)
			}
		}
	}
	var settled bool
	if err := d.Raw(`SELECT reserved_minor=0 AND committed_minor=ceiling_minor AND committed_minor=3000
		FROM reusable_payment_grants WHERE id=?`, grant.ID).Scan(&settled).Error; err != nil || !settled {
		t.Fatalf("two provider captures did not settle the exact grant ceiling: %v", err)
	}
}

func verifyTrustedQuoteCheckout(t *testing.T, scenario string) {
	d, ctx := managedQuoteIntegrationDB(t)
	const merchant = "shop"
	const account = "acct_trusted"
	if err := d.ProvisionMerchant(ctx, merchant, account); err != nil {
		t.Fatal(err)
	}
	if err := d.ProvisionMerchant(ctx, "imposter", account); err == nil {
		t.Fatal("account identity reused by another merchant")
	}
	if err := d.ProvisionMerchant(ctx, merchant, "acct_swapped"); err == nil {
		t.Fatal("merchant account replaced")
	}
	// Use a non-owner database identity even when the test connection is a superuser.
	var super bool
	if err := d.Raw("SELECT rolsuper FROM pg_roles WHERE rolname=current_user").Scan(&super).Error; err != nil {
		t.Fatal(err)
	}
	if super {
		role := "ig_quote_reader_" + uuid.New().String()[:8]
		if err := d.Exec("CREATE ROLE " + role + " NOLOGIN").Error; err != nil {
			t.Fatal(err)
		}
		defer d.Exec("DROP ROLE " + role)
		err := d.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL SESSION AUTHORIZATION " + role).Error; err != nil {
				return err
			}
			if err := (&DB{DB: tx}).ProvisionMerchant(ctx, "attacker", "acct_attacker"); err == nil {
				t.Error("non-owner provisioned a merchant")
			}
			return errors.New("rollback role test")
		})
		if err == nil || err.Error() != "rollback role test" {
			t.Fatalf("could not exercise unauthorized role: %v", err)
		}
	} else {
		t.Log("unauthorized PostgreSQL session test requires a local test superuser")
	}

	intent, purchase := uuid.NewString(), uuid.NewString()
	if err := d.Exec(`
        INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
        VALUES (?,'agent',?,'usd',2500,?,'APPROVED',now()+interval '1 hour')
    `, intent, merchant, []byte("test")).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'order','pending')", purchase, intent).Error; err != nil {
		t.Fatal(err)
	}
	input := QuoteApproval{PurchaseID: purchase, ItemID: "service", RequestKey: strings.ReplaceAll(uuid.NewString(), "-", ""), Quantity: 2, UnitPriceMinor: 1250, ExpiresAt: time.Now().Add(time.Minute)}
	limit := 2
	if scenario == "partial" {
		limit = 1
	}
	if err := d.Exec(`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'service',?)`, intent, limit).Error; err != nil {
		t.Fatal(err)
	}
	if scenario == "partial" {
		if err := d.Exec(`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'service-z',1)`, intent).Error; err != nil {
			t.Fatal(err)
		}
		for _, line := range []QuoteLine{{ItemID: "unlisted", Quantity: 1, UnitPriceMinor: 1250}, {ItemID: "service", Quantity: 2, UnitPriceMinor: 1250}} {
			bad := input
			bad.ItemID, bad.Quantity, bad.UnitPriceMinor = line.ItemID, line.Quantity, line.UnitPriceMinor
			if _, err := d.ApproveQuote(ctx, bad); !errors.Is(err, ErrQuoteMismatch) {
				t.Fatalf("unauthorized cart line accepted: %+v %v", line, err)
			}
		}
	}
	if scenario == "components" {
		input.UnitPriceMinor = 1000
		input.PayableComponents = PayableComponents{TaxMinor: 100, ShippingMinor: 150, FeesMinor: 250}
		for _, fee := range []int64{251, -1, 9223372036854775807} {
			bad := input
			bad.FeesMinor = fee
			if _, err := d.ApproveQuote(ctx, bad); !errors.Is(err, ErrQuoteMismatch) {
				t.Fatalf("invalid or excessive fee accepted: %d %v", fee, err)
			}
		}
	}
	if scenario == "partial" {
		input.ItemID, input.Quantity, input.UnitPriceMinor = "", 0, 0
		input.Lines = []QuoteLine{{ItemID: "service-z", Quantity: 1, UnitPriceMinor: 700}, {ItemID: "service", Quantity: 1, UnitPriceMinor: 800}}
	}
	bad := input
	bad.Quantity++
	if _, err := d.ApproveQuote(ctx, bad); !errors.Is(err, ErrQuoteMismatch) {
		t.Fatalf("over-limit quantity: %v", err)
	}
	bad = input
	if err := d.Raw("SELECT clock_timestamp()-interval '1 minute'").Scan(&bad.ExpiresAt).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := d.ApproveQuote(ctx, bad); !errors.Is(err, ErrQuoteMismatch) {
		t.Fatalf("expired approval: %v", err)
	}
	var q ApprovedQuote
	var err error
	if scenario == "full" {
		rival := uuid.NewString()
		if err := d.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'rival','pending')", rival, intent).Error; err != nil {
			t.Fatal(err)
		}
		type candidate struct {
			input QuoteApproval
			quote ApprovedQuote
		}
		winners := make(chan candidate, 8)
		var race sync.WaitGroup
		for i := range 8 {
			c := input
			c.RequestKey = strings.ReplaceAll(uuid.NewString(), "-", "")
			if i%2 == 1 {
				c.PurchaseID = rival
			}
			race.Add(1)
			go func() {
				defer race.Done()
				if won, err := d.ApproveQuote(ctx, c); err == nil {
					winners <- candidate{c, won}
				}
			}()
		}
		race.Wait()
		if len(winners) != 1 {
			t.Fatalf("single-use claim race produced %d winners", len(winners))
		}
		winner := <-winners
		loser := rival
		if winner.input.PurchaseID == rival {
			loser = purchase
		}
		api := accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_race_fixture"), account: account}
		if _, err := d.RequestApprovedPayment(ctx, api, loser); !errors.Is(err, ErrQuoteMismatch) || api.GetPaymentCount() != 0 {
			t.Fatalf("losing purchase reached provider mutation: %v", err)
		}
		input, q, purchase = winner.input, winner.quote, winner.input.PurchaseID
	} else {
		q, err = d.ApproveQuote(ctx, input)
	}
	wantAmount := int64(2500)
	if scenario == "partial" {
		wantAmount = 1500
	}
	if err != nil || q.AmountMinor != wantAmount || q.StripeAccountID != account || q.RequestFingerprint == "" || q.ApprovedAt.IsZero() {
		t.Fatalf("quote: %+v, %v", q, err)
	}
	t.Run("same_total_cart_substitution", func(t *testing.T) {
		tx := d.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()
		var valid bool
		if err := tx.Raw("SELECT approved_cart_is_valid(?)", purchase).Scan(&valid).Error; err != nil || !valid {
			t.Fatalf("approved cart has no valid seal: %v", err)
		}
		// Simulate isolated storage corruption without changing any price or quantity.
		if err := tx.Exec("ALTER TABLE approved_quote_lines DISABLE TRIGGER approved_quote_lines_immutable").Error; err != nil {
			t.Fatal(err)
		}
		if result := tx.Exec("UPDATE approved_quote_lines SET item_id='replacement' WHERE purchase_id=? AND item_id=?", purchase, q.ItemID); result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("could not inject cart substitution: %v", result.Error)
		}
		api := accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_cart_fixture"), account: account}
		if _, err := (&DB{DB: tx}).RequestApprovedPayment(ctx, api, purchase); !errors.Is(err, ErrQuoteMismatch) || api.GetPaymentCount() != 0 {
			t.Fatalf("same-total substituted cart reached checkout: %v", err)
		}
	})
	if scenario == "components" {
		for _, statement := range []struct{ sql, id string }{
			{"UPDATE approved_quotes SET fees_minor=fees_minor+1 WHERE purchase_id=?", purchase},
			{"UPDATE intents SET max_total_minor=max_total_minor+1 WHERE id=?", intent},
		} {
			if err := d.Exec(statement.sql, statement.id).Error; err == nil {
				t.Fatal("approved fee or ceiling was mutable")
			}
		}
	}
	if _, err := d.ApproveQuote(ctx, input); err == nil {
		t.Fatal("quote replay inserted another approval")
	}
	if err := d.Exec(`INSERT INTO intent_product_limits(intent_id,item_id,max_quantity) VALUES (?,'late-sku',1)`, intent).Error; err == nil {
		t.Fatal("added an authorized product after approval")
	}
	if err := d.Exec("INSERT INTO approved_quote_lines(purchase_id,item_id,quantity,unit_price_minor) VALUES (?,'injected',1,1)", purchase).Error; err == nil {
		t.Fatal("approved cart accepted a new line")
	}
	second := uuid.NewString()
	if err := d.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'second','pending')", second, intent).Error; err != nil {
		t.Fatal(err)
	}
	var replay sync.WaitGroup
	for range 8 {
		replay.Add(1)
		go func() {
			defer replay.Done()
			replayed := input
			replayed.PurchaseID, replayed.RequestKey = second, uuid.NewString()
			if _, err := d.ApproveQuote(ctx, replayed); !errors.Is(err, ErrQuoteMismatch) {
				t.Errorf("cross-purchase approval replay: %v", err)
			}
		}()
	}
	replay.Wait()
	var rejected int64
	if err := d.Raw(`SELECT count(*) FROM managed_approval_replay_evidence
		WHERE approval_id=? AND winning_purchase_id=? AND rejected_purchase_id=?`, intent, purchase, second).Scan(&rejected).Error; err != nil || rejected != 8 {
		t.Fatalf("missing rejected replay evidence: count=%d error=%v", rejected, err)
	}
	api := accountFixture{FakeProvider: stripe.NewFakeProvider("whsec_fixture"), account: account}
	wrong := api
	wrong.account = "acct_wrong"
	if _, err := d.RequestApprovedPayment(ctx, wrong, purchase); !errors.Is(err, ErrQuoteMismatch) || api.GetPaymentCount() != 0 {
		t.Fatalf("wrong account reached checkout: %v", err)
	}

	if err := d.ProvisionMerchant(ctx, "other-shop", "acct_other"); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	checkoutReady := make(chan struct{})
	var checkoutReadyOnce sync.Once
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if scenario == "partial" {
				if err := d.Exec("UPDATE intent_product_limits SET max_quantity=max_quantity+1 WHERE intent_id=? AND item_id='service'", intent).Error; err == nil {
					t.Error("approved product maximum changed during checkout")
				}
			}
			if err := d.Exec("UPDATE intents SET merchant_id='other-shop',stripe_account_id='acct_other' WHERE id=?", intent).Error; err == nil {
				t.Error("approved intent merchant changed during checkout")
			}
			if err := d.Exec("UPDATE approved_quotes SET quantity=3 WHERE purchase_id=?", purchase).Error; err == nil {
				t.Error("an approved quantity changed")
			}
			payment, err := d.RequestApprovedPayment(ctx, api, purchase)
			if errors.Is(err, ErrPaymentOutcomeUnknown) {
				// A competing request may see the durable key before its
				// owner has finished the first provider call.
				select {
				case <-checkoutReady:
					payment, err = d.RequestApprovedPayment(ctx, api, purchase)
				case <-ctx.Done():
					t.Errorf("initial checkout did not settle: %v", ctx.Err())
					return
				}
			}
			if err != nil || payment.AmountMinor != q.AmountMinor || payment.Currency != q.Currency {
				t.Errorf("approved checkout: %v", err)
			} else {
				checkoutReadyOnce.Do(func() { close(checkoutReady) })
			}
		}()
	}
	group.Wait()
	otherIntent := uuid.NewString()
	if err := d.Exec(`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
		VALUES (?,'agent','other-shop','usd',2500,?,'APPROVED',now()+interval '1 hour')`, otherIntent, []byte("test")).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("UPDATE purchases SET intent_id=? WHERE id=?", otherIntent, purchase).Error; err == nil {
		t.Fatal("approved purchase was reassigned to a different merchant intent")
	}
	foreign := &dispatchFixture{accountFixture: wrong, status: "requires_payment_method"}
	for _, operation := range []string{"confirm", "capture"} {
		if _, err := d.DispatchApprovedPayment(ctx, foreign, purchase, operation, 2500); !errors.Is(err, ErrQuoteMismatch) {
			t.Fatalf("wrong account reached %s: %v", operation, err)
		}
	}
	if foreign.confirms != 0 || foreign.captures != 0 {
		t.Fatal("merchant rejection occurred after an outbound mutation")
	}
	if api.GetPaymentCount() != 1 {
		t.Fatal("checkout did not converge on one provider object")
	}
	var payment string
	if err := d.Raw("SELECT provider_payment_id FROM payment_attempts WHERE purchase_id=?", purchase).Scan(&payment).Error; err != nil {
		t.Fatal(err)
	}
	if scenario == "full" {
		t.Run("storage_requires_authenticated_transition", func(t *testing.T) {
			for _, state := range []string{"processing", "succeeded", "canceled", "payment_failed"} {
				if err := d.Exec("UPDATE payment_attempts SET state=? WHERE purchase_id=?", state, purchase).Error; err == nil {
					t.Fatalf("storage accepted unauthenticated transition to %s", state)
				}
			}
			var state string
			if err := d.Raw("SELECT state FROM payment_attempts WHERE purchase_id=?", purchase).Scan(&state).Error; err != nil || state != "pending" {
				t.Fatalf("a rejected transition changed the attempt: %s %v", state, err)
			}
		})
	}
	unapproved := provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment, AccountID: account,
		Type: "payment_intent.succeeded", PaymentStatus: "succeeded", AmountReceivedMinor: 2500, Currency: "usd",
		Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true, PayloadDigest: []byte("fixture"), ReceivedAt: time.Now()}
	if err := d.AcceptStripeEvent(ctx, unapproved); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
		t.Fatal("could not inspect unauthorized success", err)
	}
	var unauthorizedReason string
	if err := d.Raw(`SELECT i.processing_reason FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
        WHERE e.provider_event_id=?`, unapproved.EventID).Scan(&unauthorizedReason).Error; err != nil || unauthorizedReason != "quote_capture_not_authorized" {
		t.Fatalf("unauthorized success was not quarantined: %q %v", unauthorizedReason, err)
	}
	if err := d.SetInitialInventory(ctx, merchant, "service", 2); err != nil {
		t.Fatal(err)
	}
	if scenario == "partial" {
		if err := d.Exec("UPDATE sandbox_inventory SET available=1 WHERE merchant_id=? AND item_id='service'", merchant).Error; err != nil {
			t.Fatal(err)
		}
		if err := d.SetInitialInventory(ctx, merchant, "service-z", 1); err != nil {
			t.Fatal(err)
		}
	}

	dispatched := &dispatchFixture{accountFixture: api, status: "requires_payment_method"}

	if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", q.AmountMinor); !errors.Is(err, ErrPaymentOutcomeUnknown) {
		t.Fatalf("capture before confirmation: %v", err)
	}
	for _, inactive := range []string{"REVOKED", "EXPIRED"} {
		want := ErrQuoteMismatch
		tx := d.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()
		if inactive == "REVOKED" {
			want = ErrApprovalRevoked
			if err := tx.Exec("UPDATE intents SET status='REVOKED' WHERE id=?", intent).Error; err != nil {
				t.Fatal(err)
			}
			if err := tx.Exec("UPDATE intents SET status='APPROVED' WHERE id=?", intent).Error; err != nil {
				t.Fatal(err)
			}
			var revocations int64
			if err := tx.Table("managed_revocation_evidence").Where("intent_id=?", intent).Count(&revocations).Error; err != nil || revocations != 1 {
				t.Fatalf("revocation evidence was lost: count=%d error=%v", revocations, err)
			}
		} else {
			if err := tx.Exec("UPDATE intents SET expires_at=now()-interval '1 second' WHERE id=?", intent).Error; err != nil {
				t.Fatal(err)
			}
		}
		if _, err := (&DB{DB: tx}).DispatchApprovedPayment(ctx, dispatched, purchase, "confirm", 0); !errors.Is(err, want) || dispatched.confirms != 0 {
			t.Fatalf("%s intent reached confirmation: %v", inactive, err)
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
		}
	}
	preparedGateChecked := false
	if _, err := d.dispatchApprovedPayment(ctx, dispatched, purchase, "confirm", 0, nil, func(phase string) {
		if phase == "after_prepare" {
			preparedGateChecked = true
			if err := d.GrantReferenceProvisional(ctx, dispatched, purchase); !errors.Is(err, ErrQuoteMismatch) {
				t.Fatalf("preparation alone allowed provisional fulfillment: %v", err)
			}
			if scenario == "full" {
				for _, attempt := range []struct {
					sql  string
					args []any
				}{
					{`INSERT INTO business_effects(id,purchase_id,effect_type,effect_key,state) VALUES (?,?,'sandbox_receipt','purchase_receipt','completed')`, []any{uuid.NewString(), purchase}},
					{"INSERT INTO local_entitlements(purchase_id,quantity) VALUES (?,1)", []any{purchase}},
					{"UPDATE inventory_reservations SET status='consumed' WHERE purchase_id=?", []any{purchase}},
					{"INSERT INTO reference_external_entitlements(purchase_id) VALUES (?)", []any{purchase}},
				} {
					if err := d.Exec(attempt.sql, attempt.args...).Error; err == nil {
						t.Fatalf("database accepted unauthorized fulfillment: %s", attempt.sql)
					}
				}
			}
		}
	}); err != nil || !preparedGateChecked {
		t.Fatalf("provisional boundary test did not confirm: %v", err)
	}
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "confirm", 0); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if scenario == "failure" {
		snapshot, err := dispatched.RetrievePayment(ctx, payment)
		if err != nil {
			t.Fatal(err)
		}
		fixture := provisionalEvidenceFixture{account: account, payment: snapshot}
		for _, test := range []struct {
			name   string
			update func(*provisionalEvidenceFixture)
			want   error
		}{
			{"ambiguous", func(f *provisionalEvidenceFixture) { f.payment.Status = "processing" }, ErrPaymentOutcomeUnknown},
			{"stale", func(f *provisionalEvidenceFixture) { f.payment.Status = "canceled" }, ErrPaymentOutcomeUnknown},
			{"payment substitution", func(f *provisionalEvidenceFixture) { f.payment.ProviderID = "pi_other" }, ErrPaymentOutcomeUnknown},
			{"foreign account", func(f *provisionalEvidenceFixture) { f.account = "acct_foreign" }, ErrQuoteMismatch},
		} {
			candidate := fixture
			test.update(&candidate)
			if err := d.GrantReferenceProvisional(ctx, candidate, purchase); !errors.Is(err, test.want) {
				t.Fatalf("%s: %v", test.name, err)
			}
		}
		func() {
			tx := d.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			defer tx.Rollback()
			if err := tx.Exec("UPDATE intents SET status='REVOKED' WHERE id=?", intent).Error; err != nil {
				t.Fatal(err)
			}
			if err := (&DB{DB: tx}).GrantReferenceProvisional(ctx, fixture, purchase); !errors.Is(err, ErrQuoteMismatch) {
				t.Fatalf("revocation allowed a provisional grant: %v", err)
			}
		}()
		if os.Getenv("INTENTGUARD_PROCESS_RECOVERY") == "1" {
			runProvisionalGrantChild(t, ctx, d, purchase)
		}
	}
	for range 4 {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := d.GrantReferenceProvisional(ctx, dispatched, purchase); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	provisional, err := d.ProvisionalGrantTrace(ctx, purchase)
	if err != nil || len(provisional) != 1 {
		t.Fatalf("provisional trace: %v", err)
	}
	if err := trace.VerifyChain(provisional); err != nil {
		t.Fatal(err)
	}
	if findings := invariants.NewLCY02().Check(provisional, invariants.CheckContext{}); len(findings) != 0 {
		t.Fatalf("LCY-02: %+v", findings)
	}
	if scenario == "failure" {
		if err := d.Exec("UPDATE provisional_grant_authorizations SET destination='foreign' WHERE purchase_id=?", purchase).Error; err == nil {
			t.Fatal("retained grant destination was mutable")
		}
	}
	if scenario == "expiry" {
		if err := d.Exec("UPDATE intents SET expires_at=now()-interval '1 second' WHERE id=?", intent).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", q.AmountMinor); !errors.Is(err, ErrQuoteMismatch) || dispatched.captures != 0 {
			t.Fatalf("expired capture sent a mutation: calls=%d error=%v", dispatched.captures, err)
		}
		if recovered, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "confirm", 0); err != nil || recovered.Status != "requires_capture" || dispatched.confirms != 1 {
			t.Fatalf("expired confirmation did not reconcile read-only: %+v count=%d error=%v", recovered, dispatched.confirms, err)
		}
		if err := d.ReleaseExpiredApprovedInventory(ctx, dispatched, purchase); !errors.Is(err, ErrPaymentOutcomeUnknown) {
			t.Fatalf("ambiguous authorization release: %v", err)
		}
		var held int64
		if err := d.Table("inventory_reservations").Where("purchase_id=? AND status='held'", purchase).Count(&held).Error; err != nil || held != 1 {
			t.Fatalf("ambiguous outcome lost its hold: %d %v", held, err)
		}
		dispatched.status = "canceled"
		if err := d.ReleaseExpiredApprovedInventory(ctx, dispatched, purchase); err != nil {
			t.Fatal(err)
		}
		if err := d.ReleaseExpiredApprovedInventory(ctx, dispatched, purchase); !errors.Is(err, ErrQuoteMismatch) {
			t.Fatalf("repeat release: %v", err)
		}
		for _, snapshot := range []struct{ eventType, status string }{
			{"payment_intent.canceled", "canceled"},
			{"payment_intent.payment_failed", "requires_payment_method"},
		} {
			digest := sha256.Sum256([]byte(snapshot.eventType))
			if err := d.AcceptStripeEvent(ctx, provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment, AccountID: account,
				Type: snapshot.eventType, PaymentStatus: snapshot.status, ObjectAmountMinor: q.AmountMinor, Currency: q.Currency,
				Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true, PayloadDigest: digest[:], ReceivedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
				t.Fatalf("delayed provider snapshot: %v", err)
			}
		}
		events, err := d.ManagedStripeLifecycleTrace(ctx, purchase)
		if err != nil || len(events) != 2 {
			t.Fatalf("expected pending and verified cancellation only: %v", err)
		}
		if err := trace.VerifyChain(events); err != nil {
			t.Fatal(err)
		}
		if findings := invariants.NewLCY01().Check(events, invariants.CheckContext{}); len(findings) != 0 {
			t.Fatalf("cancellation causality: %+v", findings)
		}
		if findings := invariants.NewLCY11().Check(events, invariants.CheckContext{}); len(findings) != 0 {
			t.Fatalf("cancellation effects: %+v", findings)
		}
		t.Run("cancellation_audit_detects_retained_stock", func(t *testing.T) {
			tx := d.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			defer tx.Rollback()
			if err := tx.Exec("UPDATE inventory_reservations SET status='held' WHERE purchase_id=?", purchase).Error; err != nil {
				t.Fatal(err)
			}
			evidence, err := (&DB{DB: tx}).ManagedStripeLifecycleTrace(ctx, purchase)
			if err != nil {
				t.Fatal(err)
			}
			findings := invariants.NewLCY11().Check(evidence, invariants.CheckContext{})
			if len(findings) != 1 || findings[0].Severity != "error" || findings[0].Explanation != "canceled payment retained reserved inventory" {
				t.Fatalf("retained stock missed by cancellation audit: %+v", findings)
			}
		})
		var available int64
		if err := d.Raw("SELECT available FROM sandbox_inventory WHERE merchant_id=? AND item_id='service'", merchant).Scan(&available).Error; err != nil || available != 2 {
			t.Fatalf("stock restored incorrectly: %d %v", available, err)
		}
		return
	}
	if scenario == "failure" {
		checkAccess := func(want bool) {
			t.Helper()
			got, err := (ReferenceCompensation{Database: d}).ProvisionalAccess(ctx, purchase)
			if err != nil || got != want {
				t.Fatalf("provisional access=%t, expected %t: %v", got, want, err)
			}
		}
		checkAccess(true)
		digest := sha256.Sum256([]byte("async failure"))
		failure := provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment, AccountID: account,
			Type: "payment_intent.payment_failed", PaymentStatus: "requires_payment_method", ObjectAmountMinor: 2500, Currency: "usd",
			Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true, PayloadDigest: digest[:], ReceivedAt: time.Now()}
		if err := d.AcceptStripeEvent(ctx, failure); err != nil {
			t.Fatal(err)
		}
		checkAccess(false)
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("defer unavailable provider observation: %v", err)
		}
		var deferred int64
		if err := d.Raw(`SELECT count(*) FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id
			WHERE e.provider_event_id=? AND i.processing_state='queued' AND i.classification_retry_at>clock_timestamp()
			AND i.processing_reason='provisional_failure_read_unavailable'`, failure.EventID).Scan(&deferred).Error; err != nil || deferred != 1 {
			t.Fatalf("provider outage did not persist a delayed retry: %d %v", deferred, err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); ok || err != nil {
			t.Fatalf("queued work ignored its retry delay: %t %v", ok, err)
		}
		if err := d.Exec(`UPDATE inbox SET classification_retry_at=clock_timestamp()-interval '1 second' WHERE provider_event_id=(
			SELECT id FROM provider_events WHERE provider_event_id=?)`, failure.EventID).Error; err != nil {
			t.Fatal(err)
		}
		d.SetStripeFailureReader(dispatched)
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("observe obsolete delivery: %v", err)
		}
		var obsolete int64
		if err := d.Raw(`SELECT count(*) FROM provisional_failure_observations o JOIN inbox i USING(provider_event_id)
			WHERE o.purchase_id=? AND o.provider_status='requires_capture' AND i.processing_state='ignored'`, purchase).Scan(&obsolete).Error; err != nil || obsolete != 1 {
			t.Fatalf("stale failure was not held back: %d %v", obsolete, err)
		}
		checkAccess(true)
		dispatched.status = "requires_payment_method"
		failure.EventID = uuid.NewString()
		if err := d.AcceptStripeEvent(ctx, failure); err != nil {
			t.Fatal(err)
		}
		rollback := errors.New("worker interruption")
		if _, err := d.processStripeInbox(ctx, func(boundary string) error {
			if boundary == "before_commit" {
				return rollback
			}
			return nil
		}); !errors.Is(err, rollback) {
			t.Fatalf("expected failure transaction interruption: %v", err)
		}
		var jobs int64
		if err := d.Table("compensation_jobs").Count(&jobs).Error; err != nil || jobs != 0 {
			t.Fatalf("compensation survived rollback: %d %v", jobs, err)
		}
		checkAccess(false)
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("retry failed event: %v", err)
		}
		checkAccess(false)
		var confirmed int64
		if err := d.Raw(`SELECT count(*) FROM provisional_failure_observations WHERE purchase_id=? AND provider_status='requires_payment_method'`, purchase).Scan(&confirmed).Error; err != nil || confirmed != 1 {
			t.Fatalf("verified failure evidence did not commit exactly once: %d %v", confirmed, err)
		}
		t.Run("immutable_grant_retains_compensation_obligation", func(t *testing.T) {
			tx := d.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			defer tx.Rollback()
			for _, statement := range []string{"DELETE FROM compensation_jobs WHERE purchase_id=?", "DELETE FROM reference_external_entitlements WHERE purchase_id=?"} {
				if err := tx.Exec(statement, purchase).Error; err != nil {
					t.Fatal(err)
				}
			}
			isolated := &DB{DB: tx}
			events, err := isolated.CompensationTrace(ctx, purchase)
			if err != nil || len(events) != 1 {
				t.Fatalf("missing durable compensation obligation: %d %v", len(events), err)
			}
			if findings := invariants.NewLCY09().Check(events, invariants.CheckContext{}); len(findings) != 1 || findings[0].Severity != "error" {
				t.Fatalf("missing job and destination row were not detected: %+v", findings)
			}
			if err := enqueueCompensation(tx, purchase); err != nil {
				t.Fatal(err)
			}
			var jobs int64
			if err := tx.Table("compensation_jobs").Where("purchase_id=? AND state='queued'", purchase).Count(&jobs).Error; err != nil || jobs != 1 {
				t.Fatalf("immutable grant did not retain a queued reversal: %d %v", jobs, err)
			}
		})
		if ok, err := d.ProcessCompensation(ctx, ReferenceCompensation{Database: d}); !ok || err != nil {
			t.Fatalf("reverse provisional grant: %v", err)
		}
		checkAccess(false)
		var got struct {
			Available   int64
			Status, Job string
			Reversed    bool
		}
		if err := d.Raw(`
            SELECT s.available,r.status,j.state AS job,e.reversed_at IS NOT NULL AS reversed
            FROM sandbox_inventory s JOIN inventory_reservations r ON r.purchase_id=?
            JOIN compensation_jobs j ON j.purchase_id=r.purchase_id JOIN reference_external_entitlements e ON e.purchase_id=r.purchase_id
            WHERE s.merchant_id=? AND s.item_id='service'
        `, purchase, merchant).Scan(&got).Error; err != nil || got.Available != 2 || got.Status != "released" || got.Job != "completed" || !got.Reversed {
			t.Fatalf("async recovery effects: %+v %v", got, err)
		}
		if ok, err := d.ProcessCompensation(ctx, ReferenceCompensation{Database: d}); ok || err != nil {
			t.Fatalf("completed compensation was dispatched again: %v %v", ok, err)
		}
		compensation, err := d.CompensationTrace(ctx, purchase)
		if err != nil || len(compensation) != 1 {
			t.Fatalf("missing compensation evidence: %v", err)
		}
		if err := trace.VerifyChain(compensation); err != nil {
			t.Fatal(err)
		}
		if findings := invariants.NewLCY09().Check(compensation, invariants.CheckContext{}); len(findings) != 0 {
			t.Fatalf("LCY-09: %+v", findings)
		}
		return
	}
	if dispatched.confirms != 1 {
		t.Fatalf("confirm calls=%d", dispatched.confirms)
	}
	if scenario == "partial" {
		if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", 799); !errors.Is(err, ErrQuoteMismatch) {
			t.Fatalf("fractional unit capture accepted: %v", err)
		}
		if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", 800); !errors.Is(err, ErrPaymentOutcomeUnknown) {
			t.Fatalf("partial capture response: %v", err)
		}
		if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", 800); err != nil || dispatched.captures != 1 {
			t.Fatalf("ambiguous partial capture replay: %v", err)
		}
		digest := sha256.Sum256([]byte("partial capture"))
		classifier := &refundBalanceFixture{account: account, payment: payment, fail: true}
		d.SetStripeRefundClassifier(classifier)
		submitOn := func(target *DB, event provider.ProviderEvent) {
			t.Helper()
			event.EventID, event.PaymentID, event.Currency = uuid.NewString(), payment, "usd"
			if event.AccountID == "" {
				event.AccountID = account
			}
			event.ChargeID = "ch_partial_fixture"
			event.Origin, event.TestMode, event.VerifiedSignature = "stripe_sandbox", true, true
			event.PayloadDigest, event.ReceivedAt = digest[:], time.Now()
			if err := target.AcceptStripeEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
			if ok, err := target.ProcessStripeInbox(ctx); !ok || err != nil {
				t.Fatalf("partial event: %v", err)
			}
		}
		submit := func(event provider.ProviderEvent) { submitOn(d, event) }
		reversal := provider.ProviderEvent{Type: "refund.updated", ProviderID: "re_release", PaymentStatus: "succeeded", ObjectAmountMinor: 700}
		submit(reversal)
		submit(provider.ProviderEvent{Type: "payment_intent.succeeded", PaymentStatus: "succeeded", AmountReceivedMinor: 800})
		check := func(wantReversed, wantLedger int64) {
			t.Helper()
			var got struct{ Available, Quantity, ReversedQuantity, Net int64 }
			err := d.Raw(`
                SELECT (SELECT sum(available) FROM sandbox_inventory WHERE merchant_id=s.merchant_id) AS available,e.quantity,e.reversed_quantity,
                  (SELECT sum(amount_minor) FROM ledger_entries WHERE purchase_id=e.purchase_id) AS net
                FROM sandbox_inventory s CROSS JOIN local_entitlements e WHERE e.purchase_id=? AND s.merchant_id=? AND s.item_id='service'
            `, purchase, merchant).Scan(&got).Error
			if err != nil || got.Available != 1 || got.Quantity != 1 || got.ReversedQuantity != wantReversed || got.Net != wantLedger {
				t.Fatalf("partial allocation: %+v %v", got, err)
			}
		}
		check(0, 800)

		if ok, err := d.ProcessStripeInbox(ctx); err != nil || !ok {
			t.Fatalf("classification retry: %v %v", ok, err)
		}
		var queued int64
		if err := d.Table("inbox").Where("processing_reason='refund_classification_unavailable' AND classification_retry_at IS NOT NULL").Count(&queued).Error; err != nil || queued != 1 {
			t.Fatalf("classification outage was not deferred: %d %v", queued, err)
		}
		check(0, 800)
		classifier.fail = false
		if err := d.Exec("UPDATE inbox SET classification_retry_at=now() WHERE processing_reason='refund_classification_unavailable'").Error; err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); err != nil || !ok {
			t.Fatalf("recover reversal classification: %v %v", ok, err)
		}
		submit(reversal)
		wrong := reversal
		wrong.AccountID = "acct_foreign"
		submit(wrong)
		var releases int64
		if err := d.Table("stripe_refund_balance_evidence").Where("category='partial_capture_reversal'").Count(&releases).Error; err != nil || releases != 1 {
			t.Fatalf("duplicate or missing reversal evidence: %d %v", releases, err)
		}
		check(0, 800)
		t.Run("genuine_full_800", func(t *testing.T) {
			tx := d.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			defer tx.Rollback()
			probe := &DB{DB: tx, refundClassifier: classifier}
			submitOn(probe, provider.ProviderEvent{Type: "refund.created", ProviderID: "re_full", PaymentStatus: "succeeded", ObjectAmountMinor: 800})
			var evidence struct {
				State                   string
				Captured, Refunded, Net int64
			}
			if err := tx.Raw(`SELECT p.state,a.refunded_minor AS refunded,
				(SELECT sum(amount_minor) FROM ledger_entries WHERE purchase_id=p.id AND entry_type='capture') AS captured,
				(SELECT sum(amount_minor) FROM ledger_entries WHERE purchase_id=p.id) AS net
				FROM purchases p JOIN payment_attempts a ON a.purchase_id=p.id WHERE p.id=?`, purchase).Scan(&evidence).Error; err != nil || evidence.State != "refunded" || evidence.Captured != 800 || evidence.Refunded != 800 || evidence.Net != 0 {
				t.Fatalf("genuine full refund evidence: %+v %v", evidence, err)
			}
		})
		var allocatedItem string
		if err := d.Raw("SELECT item_id FROM local_entitlement_items WHERE purchase_id=?", purchase).Scan(&allocatedItem).Error; err != nil || allocatedItem != "service" {
			t.Fatalf("capture did not allocate canonical first item: %q %v", allocatedItem, err)
		}
		submit(provider.ProviderEvent{Type: "refund.created", ProviderID: "re_excess", PaymentStatus: "succeeded", ObjectAmountMinor: 801})
		check(0, 800)
		submit(provider.ProviderEvent{Type: "refund.created", ProviderID: "re_part1", PaymentStatus: "succeeded", ObjectAmountMinor: 700})
		check(0, 100)
		submit(provider.ProviderEvent{Type: "refund.created", ProviderID: "re_part2", PaymentStatus: "succeeded", ObjectAmountMinor: 100})
		check(1, 0)
		return
	}
	if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", 2501); !errors.Is(err, ErrQuoteMismatch) {
		t.Fatalf("overcapture: %v", err)
	}
	if scenario == "components" {
		if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", 2000); !errors.Is(err, ErrQuoteMismatch) || dispatched.captures != 0 {
			t.Fatalf("item-only capture dispatched against component-bearing quote: %v", err)
		}
	}
	if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", 2500); !errors.Is(err, ErrPaymentOutcomeUnknown) {
		t.Fatalf("capture timeout: %v", err)
	}
	if _, err := d.DispatchApprovedPayment(ctx, dispatched, purchase, "capture", 2500); err != nil || dispatched.captures != 1 {
		t.Fatalf("capture recovery recreated request: %v", err)
	}
	digest := sha256.Sum256([]byte("local quote fixture"))
	if scenario == "components" {
		for _, amount := range []int64{2501, 2500} {
			if err := d.AcceptStripeEvent(ctx, provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment,
				AccountID: account, ChargeID: "ch_ceiling_fixture", Type: "payment_intent.succeeded", PaymentStatus: "succeeded",
				AmountReceivedMinor: amount, Currency: "usd", Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true,
				PayloadDigest: digest[:], ReceivedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if amount == 2500 {
				rollback := errors.New("interrupt capture settlement")
				if _, err := d.processStripeInbox(ctx, func(boundary string) error {
					if boundary == "before_commit" {
						return rollback
					}
					return nil
				}); !errors.Is(err, rollback) {
					t.Fatalf("expected worker rollback: %v", err)
				}
				if seen, err := d.ObservePurchaseQuiescence(ctx, purchase); err != nil || seen.Receipts != 0 || seen.CapturedMinor != 0 {
					t.Fatalf("interrupted settlement leaked effects: %+v %v", seen, err)
				}
			}
			if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
				t.Fatalf("process amount evidence: %v %v", ok, err)
			}
			seen, err := d.ObservePurchaseQuiescence(ctx, purchase)
			if err != nil || (amount == 2501 && (seen.Receipts != 0 || seen.CapturedMinor != 0)) ||
				(amount == 2500 && (seen.Receipts != 1 || seen.CapturedMinor != 2500 || seen.EntitlementGrants != 1)) {
				t.Fatalf("final payable ceiling evidence: %+v %v", seen, err)
			}
		}
		return
	}
	if scenario == "recovery" {
		eventID := uuid.NewString()
		if err := d.AcceptStripeEvent(ctx, provider.ProviderEvent{EventID: eventID, PaymentID: payment,
			ChargeID: "ch_recovered_fixture", Type: "payment_intent.succeeded", PaymentStatus: "succeeded",
			AmountReceivedMinor: 2500, Currency: "usd", Origin: "stripe_sandbox", VerifiedSignature: true,
			TestMode: true, PayloadDigest: digest[:], ReceivedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("quarantine worker: %v %v", ok, err)
		}
		good := captureEvidenceFixture{account: account, charge: provider.CapturedCharge{
			ID: "ch_recovered_fixture", PaymentStatus: "succeeded", Currency: "usd", CapturedMinor: 2500}}
		for name, mutate := range map[string]func(*captureEvidenceFixture){
			"wrong_account":    func(f *captureEvidenceFixture) { f.account = "acct_other" },
			"wrong_amount":     func(f *captureEvidenceFixture) { f.charge.CapturedMinor-- },
			"wrong_currency":   func(f *captureEvidenceFixture) { f.charge.Currency = "eur" },
			"not_succeeded":    func(f *captureEvidenceFixture) { f.charge.PaymentStatus = "requires_capture" },
			"wrong_charge":     func(f *captureEvidenceFixture) { f.charge.ID = "ch_wrong" },
			"already_refunded": func(f *captureEvidenceFixture) { f.charge.RefundedMinor = 1 },
		} {
			t.Run(name, func(t *testing.T) {
				bad := good
				mutate(&bad)
				if applied, err := d.RecoverStripeCapture(ctx, bad, purchase, eventID, payment); applied || err == nil {
					t.Fatalf("bad recovery: %v %v", applied, err)
				}
				if observed, err := d.ObservePurchaseQuiescence(ctx, purchase); err != nil || observed.State != "pending" || observed.Review != 2 || observed.Receipts != 0 {
					t.Fatalf("invalid recovery mutated settlement: %+v %v", observed, err)
				}
			})
		}
		for _, wantApplied := range []bool{true, false} {
			if applied, err := d.RecoverStripeCapture(ctx, good, purchase, eventID, payment); applied != wantApplied || err != nil {
				t.Fatalf("recovery/replay: applied=%v want=%v err=%v", applied, wantApplied, err)
			}
		}
		// The unrelated unauthorized success in the setup must still require review.
		if observed, err := d.ObservePurchaseQuiescence(ctx, purchase); err != nil || observed.State != "succeeded" || observed.Review != 1 || observed.Receipts != 1 || observed.CapturedMinor != 2500 || observed.EntitlementGrants != 1 {
			t.Fatalf("recovery did not converge: %+v %v", observed, err)
		}
		var preserved int64
		if err := d.Raw(`SELECT count(*) FROM stripe_capture_recoveries r JOIN provider_events e ON e.id=r.provider_event_id
			JOIN inbox i ON i.provider_event_id=e.id WHERE r.purchase_id=? AND e.provider_event_id=?
			AND e.verified_signature AND e.payload_digest=? AND e.stripe_account_id IS NULL
			AND i.processing_state='needs_review' AND i.processing_reason='stripe_account_binding_mismatch'`, purchase, eventID, digest[:]).Scan(&preserved).Error; err != nil || preserved != 1 {
			t.Fatalf("recovery did not preserve original evidence and one audit record: %d %v", preserved, err)
		}
		return
	}
	t.Run("delayed_decline_preserves_authorized_capture", func(t *testing.T) {
		event := provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment, AccountID: account,
			Type: "payment_intent.payment_failed", PaymentStatus: "requires_payment_method", ObjectAmountMinor: 2500,
			Currency: "usd", Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true,
			PayloadDigest: digest[:], ReceivedAt: time.Now()}
		if err := d.AcceptStripeEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("process delayed decline: %v", err)
		}
		var hold string
		if err := d.Raw("SELECT status FROM inventory_reservations WHERE purchase_id=?", purchase).Scan(&hold).Error; err != nil || hold != "held" {
			t.Fatalf("delayed decline released the authorized hold: %s %v", hold, err)
		}
	})
	t.Run("audit_exact_cart_authorization", func(t *testing.T) {
		events, err := d.DispatchExpiryTrace(ctx, purchase)
		if err != nil || len(events) == 0 {
			t.Fatalf("export durable checkout evidence: %v", err)
		}
		if err := trace.VerifyChain(events); err != nil {
			t.Fatal(err)
		}
		for _, monitor := range []invariants.Invariant{invariants.NewBND09(), invariants.NewBND10(), invariants.NewBND12()} {
			if findings := monitor.Check(events, invariants.CheckContext{}); len(findings) != 0 {
				t.Fatalf("%s dispatch evidence did not verify: %+v", monitor.ID(), findings)
			}
		}
	})
	for _, supplied := range []string{"acct_wrong", account} {
		if err := d.AcceptStripeEvent(ctx, provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment,
			AccountID: supplied, ChargeID: "ch_quote_fixture", Type: "payment_intent.succeeded", PaymentStatus: "succeeded", AmountReceivedMinor: 2500, Currency: "usd",
			Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true, PayloadDigest: digest[:], ReceivedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("process quote event: %v", err)
		}
		var effects int64
		if err := d.Table("business_effects").Where("purchase_id=?", purchase).Count(&effects).Error; err != nil {
			t.Fatal(err)
		}
		if (supplied == account && effects != 1) || (supplied != account && effects != 0) {
			t.Fatalf("wrong scoped effect count: %d", effects)
		}
	}
	for _, charge := range []string{"ch_quote_fixture", "ch_conflict_fixture"} {
		eventID := uuid.NewString()
		if err := d.AcceptStripeEvent(ctx, provider.ProviderEvent{EventID: eventID, PaymentID: payment, AccountID: account, ChargeID: charge,
			Type: "payment_intent.succeeded", PaymentStatus: "succeeded", AmountReceivedMinor: 2500, Currency: "usd", Origin: "stripe_sandbox",
			VerifiedSignature: true, TestMode: true, PayloadDigest: digest[:], ReceivedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); err != nil || !ok {
			t.Fatalf("success replay: %v %v", ok, err)
		}
		var state string
		if err := d.Raw(`SELECT x.processing_state FROM inbox x JOIN provider_events e ON e.id=x.provider_event_id WHERE e.provider_event_id=?`, eventID).Scan(&state).Error; err != nil {
			t.Fatal(err)
		}
		if (charge == "ch_quote_fixture" && state != "processed") || (charge != "ch_quote_fixture" && state != "needs_review") {
			t.Fatalf("unexpected replay state: %s", state)
		}
	}
	var counts struct{ Captures, Claims, Entitlements int64 }
	if err := d.Raw(`SELECT (SELECT count(*) FROM ledger_entries WHERE purchase_id=? AND entry_type='capture') AS captures,
		(SELECT count(*) FROM single_use_capture_consumption WHERE purchase_id=?) AS claims,
		(SELECT count(*) FROM local_entitlements WHERE purchase_id=?) AS entitlements`, purchase, purchase, purchase).Scan(&counts).Error; err != nil || counts.Captures != 1 || counts.Claims != 1 || counts.Entitlements != 1 {
		t.Fatalf("duplicate effects on success replay: %+v %v", counts, err)
	}
	t.Run("audit_checkout_and_terminal_state", func(t *testing.T) {
		ordinary, err := d.OrdinaryFulfillmentTrace(ctx, purchase)
		if err != nil || len(ordinary) < 4 {
			t.Fatalf("missing ordinary effect evidence: %v", err)
		}
		if err := trace.VerifyChain(ordinary); err != nil {
			t.Fatal(err)
		}
		if findings := invariants.NewLCY02().Check(ordinary, invariants.CheckContext{}); len(findings) != 0 {
			t.Fatalf("ordinary fulfillment: %+v", findings)
		}
		if findings := invariants.NewLCY02().Check(append(ordinary, ordinary[0]), invariants.CheckContext{}); len(findings) != 1 || findings[0].Severity != "error" {
			t.Fatalf("duplicate ordinary effect was not detected: %+v", findings)
		}
		if err := d.Exec("UPDATE payment_attempts SET state='pending' WHERE purchase_id=?", purchase).Error; err == nil {
			t.Fatal("database accepted terminal state regression")
		}
		for _, check := range []struct {
			export  func(context.Context, string) ([]trace.Event, error)
			monitor invariants.Invariant
		}{
			{d.CheckoutCreationTrace, invariants.NewLCY07()},
			{d.CheckoutCreationTrace, invariants.NewLCY08()},
			{d.CheckoutCreationTrace, invariants.NewBND10()},
			{d.ManagedStripeLifecycleTrace, invariants.NewLCY06()},
			{d.ManagedStripeLifecycleTrace, invariants.NewLCY01()},
		} {
			events, err := check.export(ctx, purchase)
			if err != nil || len(events) < 2 {
				t.Fatalf("missing journal evidence for %s: %v", check.monitor.ID(), err)
			}
			if err := trace.VerifyChain(events); err != nil {
				t.Fatal(err)
			}
			if findings := check.monitor.Check(events, invariants.CheckContext{}); len(findings) != 0 {
				t.Fatalf("%s: %+v", check.monitor.ID(), findings)
			}
		}
	})
	t.Run("single_use_historical_backfill", func(t *testing.T) {
		sql, err := os.ReadFile("../migrations/0029_single_use_capture_consumption.sql")
		if err != nil {
			t.Fatal(err)
		}
		for _, ambiguous := range []bool{false, true} {
			func() {
				tx := d.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				defer tx.Rollback()
				// Emulate the preceding schema only within an isolated rollback.
				if err := tx.Exec(`DROP TABLE post_capture_fulfillment_authorizations; DROP VIEW verified_fulfillment_capture_evidence;
					DROP VIEW single_use_capture_unverified; DROP TABLE single_use_capture_consumption;
					DROP TRIGGER managed_payment_request_binding ON payment_requests;
					DROP TRIGGER managed_payment_attempt_binding ON payment_attempts; DROP FUNCTION guard_managed_payment_identity()`).Error; err != nil {
					t.Fatal(err)
				}
				if ambiguous {
					if err := tx.Exec("DELETE FROM ledger_entries WHERE purchase_id=? AND entry_type='capture'", purchase).Error; err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Exec(string(sql)).Error; err != nil {
					t.Fatal(err)
				}
				var verified, unverified int64
				if err := tx.Table("single_use_capture_consumption").Where("intent_id=?", intent).Count(&verified).Error; err != nil {
					t.Fatal(err)
				}
				if err := tx.Table("single_use_capture_unverified").Where("intent_id=?", intent).Count(&unverified).Error; err != nil {
					t.Fatal(err)
				}
				if (!ambiguous && (verified != 1 || unverified != 0)) || (ambiguous && (verified != 0 || unverified != 1)) {
					t.Fatalf("historical backfill: ambiguous=%v verified=%d unverified=%d", ambiguous, verified, unverified)
				}
			}()
		}
	})
	dispute := provider.ProviderEvent{PaymentID: payment, ProviderID: "dp_quote_fixture", ChargeID: "ch_quote_fixture",
		AccountID: account, Type: "charge.dispute.created", PaymentStatus: "needs_response", ObjectAmountMinor: 2500, Currency: "usd",
		Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true, PayloadDigest: digest[:], OccurredAt: time.Now(), ReceivedAt: time.Now()}
	applyDispute := func(wantActive int64) {
		t.Helper()
		dispute.EventID = uuid.NewString()
		if err := d.AcceptStripeEvent(ctx, dispute); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("dispute processing: %v", err)
		}
		var active int64
		if err := d.Table("active_local_entitlements").Where("purchase_id=?", purchase).Count(&active).Error; err != nil || active != wantActive {
			t.Fatalf("active entitlement count %d, want %d: %v", active, wantActive, err)
		}
	}
	dispute.ChargeID = "ch_wrong"
	applyDispute(1)
	dispute.ChargeID = "ch_quote_fixture"
	applyDispute(0)
	applyDispute(0)
	t.Run("same_second_disputes_reconcile_in_both_orders", func(t *testing.T) {
		for _, order := range [][2]string{{"needs_response", "under_review"}, {"under_review", "needs_response"}} {
			t.Run(order[0]+"_first", func(t *testing.T) {
				tx := d.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				defer tx.Rollback()
				target := &DB{DB: tx}
				update := dispute
				update.ProviderID = "du_same_second"
				update.Type = "charge.dispute.updated"
				update.OccurredAt = update.OccurredAt.Truncate(time.Second)
				target.SetStripeDisputeReader(disputeEvidenceFixture{account: account, result: provider.DisputeSnapshot{
					ID: update.ProviderID, PaymentID: payment, ChargeID: update.ChargeID, Currency: "usd", AmountMinor: 2500, Status: "under_review",
				}})
				for _, state := range order {
					update.EventID, update.PaymentStatus = uuid.NewString(), state
					if err := target.AcceptStripeEvent(ctx, update); err != nil {
						t.Fatal(err)
					}
					if ok, err := target.ProcessStripeInbox(ctx); !ok || err != nil {
						t.Fatalf("process %s: %t %v", state, ok, err)
					}
				}
				var count int64
				if err := tx.Raw(`SELECT count(*) FROM stripe_disputes s JOIN dispute_order_observations o USING(dispute_id)
					WHERE s.dispute_id=? AND s.status='under_review' AND o.provider_status=s.status`, update.ProviderID).Scan(&count).Error; err != nil || count != 1 {
					t.Fatalf("local dispute and authenticated status did not converge: %d %v", count, err)
				}
			})
		}
	})
	t.Run("competing_terminal_disputes_require_current_provider_result", func(t *testing.T) {
		for _, order := range [][2]string{{"lost", "won"}, {"won", "lost"}} {
			t.Run(order[0]+"_first", func(t *testing.T) {
				tx := d.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				defer tx.Rollback()
				target := &DB{DB: tx}
				terminal := dispute
				terminal.ProviderID, terminal.Type = "du_terminal_order", "charge.dispute.closed"
				terminal.OccurredAt = dispute.OccurredAt.Truncate(time.Second)
				target.SetStripeDisputeReader(disputeEvidenceFixture{account: account, result: provider.DisputeSnapshot{
					ID: terminal.ProviderID, PaymentID: payment, ChargeID: terminal.ChargeID, Currency: "usd", AmountMinor: 2500, Status: "won",
				}})
				for _, state := range order {
					terminal.EventID, terminal.PaymentStatus = uuid.NewString(), state
					if err := target.AcceptStripeEvent(ctx, terminal); err != nil {
						t.Fatal(err)
					}
					if ok, err := target.ProcessStripeInbox(ctx); !ok || err != nil {
						t.Fatalf("process %s: %t %v", state, ok, err)
					}
				}
				if err := tx.Exec(`UPDATE inbox SET classification_retry_at=clock_timestamp()-interval '1 second' WHERE processing_reason='dispute_terminal_unresolved'`).Error; err != nil {
					t.Fatal(err)
				}
				if ok, err := target.ProcessStripeInbox(ctx); ok != (order[0] == "lost") || err != nil {
					t.Fatalf("retry competing terminal: %t %v", ok, err)
				}
				var result struct {
					Status                  string
					Observations, Reversals int64
				}
				if err := tx.Raw(`SELECT s.status,(SELECT count(*) FROM dispute_terminal_observations o WHERE o.dispute_id=s.dispute_id
					AND o.provider_status='won') AS observations,
					(SELECT count(*) FROM local_entitlements WHERE purchase_id=? AND reversed_at IS NOT NULL) AS reversals
					FROM stripe_disputes s WHERE s.dispute_id=?`, purchase, terminal.ProviderID).Scan(&result).Error; err != nil || result.Status != "won" || result.Observations != 2 || result.Reversals != 0 {
					t.Fatalf("terminal evidence or reversal depended on order: %+v %v", result, err)
				}
			})
		}
	})
	t.Run("signed_appeal_and_terminal_orders_converge", func(t *testing.T) {
		orders := [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
		for _, order := range orders {
			t.Run(fmt.Sprint(order), func(t *testing.T) {
				tx := d.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				defer tx.Rollback()
				target := &DB{DB: tx}
				const object = "du_signed_appeal_order"
				target.SetStripeDisputeReader(disputeEvidenceFixture{account: account, result: provider.DisputeSnapshot{
					ID: object, PaymentID: payment, ChargeID: dispute.ChargeID, Currency: "usd", AmountMinor: 2500, Status: "lost",
				}})
				stamp := time.Now().Unix()
				for _, i := range order {
					states := [3]string{"appeal_needs_response", "appeal_under_review", "lost"}
					kind := "charge.dispute.updated"
					if i == 2 {
						kind = "charge.dispute.closed"
					}
					raw := []byte(fmt.Sprintf(`{"id":%q,"object":"event","account":%q,"type":%q,"created":%d,"livemode":false,"data":{"object":{"id":%q,"object":"dispute","payment_intent":%q,"charge":%q,"amount":2500,"currency":"usd","status":%q}}}`,
						"evt_"+uuid.NewString(), account, kind, stamp, object, payment, dispute.ChargeID, states[i]))
					if err := target.AcceptStripeEvent(ctx, signLifecycleFixture(t, raw)); err != nil {
						t.Fatal(err)
					}
					if ok, err := target.ProcessStripeInbox(ctx); !ok || err != nil {
						t.Fatalf("apply %s: %t %v", states[i], ok, err)
					}
				}
				if err := tx.Exec(`UPDATE inbox SET classification_retry_at=clock_timestamp()-interval '1 second' WHERE processing_reason='dispute_terminal_unresolved'`).Error; err != nil {
					t.Fatal(err)
				}
				if _, err := target.ProcessStripeInbox(ctx); err != nil {
					t.Fatal(err)
				}
				var seen struct {
					Status                    string
					Applied, Reversed, Ledger int64
				}
				if err := tx.Raw(`SELECT s.status,
					(SELECT count(*) FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id WHERE e.provider_object_id=s.dispute_id AND i.processing_state='processed') AS applied,
					(SELECT count(*) FROM local_entitlements WHERE purchase_id=? AND reversed_at IS NOT NULL) AS reversed,
					(SELECT count(*) FROM ledger_entries WHERE purchase_id=? AND source='stripe') AS ledger
					FROM stripe_disputes s WHERE s.dispute_id=?`, purchase, purchase, object).Scan(&seen).Error; err != nil || seen.Status != "lost" || seen.Applied != 3 || seen.Reversed != 1 || seen.Ledger != 1 {
					t.Fatalf("fixture did not converge: %+v %v", seen, err)
				}
			})
		}
	})
	d.SetStripeDisputeReader(disputeEvidenceFixture{account: account, result: provider.DisputeSnapshot{
		ID: dispute.ProviderID, PaymentID: payment, ChargeID: dispute.ChargeID, Currency: "usd", AmountMinor: 2500, Status: "won",
	}})
	dispute.Type, dispute.PaymentStatus = "charge.dispute.closed", "won"
	dispute.OccurredAt = dispute.OccurredAt.Add(time.Second)
	applyDispute(1)
	t.Run("authenticated_appeal_holds_without_regressing_terminal_status", func(t *testing.T) {
		tx := d.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()
		target := &DB{DB: tx}
		appeal := dispute
		appeal.EventID, appeal.Type, appeal.PaymentStatus = uuid.NewString(), "charge.dispute.updated", "appeal_under_review"
		current := disputeEvidenceFixture{account: account, result: provider.DisputeSnapshot{
			ID: appeal.ProviderID, PaymentID: payment, ChargeID: appeal.ChargeID, Currency: "usd", AmountMinor: 2500, Status: appeal.PaymentStatus,
		}}
		target.SetStripeDisputeReader(current)
		if err := target.AcceptStripeEvent(ctx, appeal); err != nil {
			t.Fatal(err)
		}
		check := func(state string, active int64) {
			t.Helper()
			var seen struct {
				Status, Inbox string
				Active        int64
			}
			if err := tx.Raw(`SELECT (SELECT status FROM stripe_disputes WHERE dispute_id=?) AS status,
				(SELECT i.processing_state FROM inbox i JOIN provider_events e ON e.id=i.provider_event_id WHERE e.provider_event_id=?) AS inbox,
				(SELECT count(*) FROM active_local_entitlements WHERE purchase_id=?) AS active`, appeal.ProviderID, appeal.EventID, purchase).Scan(&seen).Error; err != nil || seen.Status != "won" || seen.Inbox != state || seen.Active != active {
				t.Fatalf("appeal changed the terminal projection or failed to control access: %+v %v", seen, err)
			}
		}
		if ok, err := target.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("reconcile open appeal: %t %v", ok, err)
		}
		check("queued", 0)
		current.result.Status = "won"
		target.SetStripeDisputeReader(current)
		if err := tx.Exec(`UPDATE inbox SET classification_retry_at=clock_timestamp()-interval '1 second' WHERE processing_reason='dispute_terminal_unresolved'`).Error; err != nil {
			t.Fatal(err)
		}
		if ok, err := target.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("reconcile decided appeal: %t %v", ok, err)
		}
		check("processed", 1)
	})
	dispute.Type, dispute.PaymentStatus = "charge.dispute.updated", "under_review"
	dispute.OccurredAt = dispute.OccurredAt.Add(-time.Second)
	applyDispute(1)
	evidence := disputeEvidenceFixture{account: account, result: provider.DisputeSnapshot{ID: dispute.ProviderID, PaymentID: payment,
		ChargeID: dispute.ChargeID, Status: "won", Currency: "usd", AmountMinor: 2500, Entries: []provider.DisputeBalanceEntry{
			{ID: "txn_debit", SourceRef: dispute.ProviderID, Currency: "usd", Category: "dispute", Status: "available", AmountMinor: -2500, FeeMinor: 1500, NetMinor: -4000},
			{ID: "txn_credit", SourceRef: dispute.ProviderID, Currency: "usd", Category: "dispute_reversal", Status: "available", AmountMinor: 2500, NetMinor: 2500},
		}}}
	pending := evidence
	pending.result.Entries = nil
	if got, err := d.ReconcileDispute(ctx, pending, dispute.ProviderID); err != nil ||
		got.Status != "unresolved" || got.Reason != "dispute_balance_evidence_pending" || got.BalanceCount != 0 {
		t.Fatalf("missing asynchronous dispute entries treated as authenticated financial evidence: %+v %v", got, err)
	}
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			got, err := d.ReconcileDispute(ctx, evidence, dispute.ProviderID)
			if err != nil || got.Status != "observed" || got.BalanceCount != 2 {
				t.Errorf("financial observations: %+v %v", got, err)
			}
		}()
	}
	group.Wait()
	var net int64
	if err := d.Raw("SELECT net_movement_minor FROM stripe_dispute_financial_exposure WHERE dispute_id=?", dispute.ProviderID).Scan(&net).Error; err != nil || net != -1500 {
		t.Fatalf("expected one fee exposure: %d %v", net, err)
	}
	evidence.result.Status = "appeal_under_review"
	got, err := d.ReconcileDispute(ctx, evidence, dispute.ProviderID)
	if err != nil || got.Reason != "dispute_status_requires_reconciliation" {
		t.Fatalf("appeal observation: %+v %v", got, err)
	}
	evidence.result.Entries[0].NetMinor--
	got, err = d.ReconcileDispute(ctx, evidence, dispute.ProviderID)
	if err != nil || got.Reason != "conflicting_dispute_balance_evidence" {
		t.Fatalf("contradictory balance: %+v %v", got, err)
	}

	event := provider.ProviderEvent{EventID: uuid.NewString(), PaymentID: payment, ProviderID: "re_quote_fixture",
		AccountID: account, Type: "refund.created", PaymentStatus: "succeeded", ObjectAmountMinor: 1000, Currency: "usd",
		Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true, PayloadDigest: digest[:], ReceivedAt: time.Now()}
	wrongCharge := event
	wrongCharge.EventID, wrongCharge.ChargeID = uuid.NewString(), "ch_wrong"
	if err := d.AcceptStripeEvent(ctx, wrongCharge); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
		t.Fatalf("inspect mismatched refund charge: %v", err)
	}
	var wrongChargeRows int64
	if err := d.Raw(`SELECT count(*) FROM inbox i JOIN provider_events e ON i.provider_event_id=e.id
		WHERE e.provider_event_id=? AND i.processing_state='needs_review' AND i.processing_reason='refund_charge_binding_mismatch'
		AND NOT EXISTS (SELECT 1 FROM stripe_refunds WHERE provider_refund_id=?)`, wrongCharge.EventID, wrongCharge.ProviderID).Scan(&wrongChargeRows).Error; err != nil || wrongChargeRows != 1 {
		t.Fatalf("mismatched captured charge changed refund state: %d %v", wrongChargeRows, err)
	}
	event.ChargeID = "ch_quote_fixture"
	if err := d.AcceptStripeEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("test rollback")
	if _, err := d.processStripeInbox(ctx, func(boundary string) error {
		if boundary == "before_commit" {
			return interrupted
		}
		return nil
	}); !errors.Is(err, interrupted) {
		t.Fatalf("expected refund transaction rollback: %v", err)
	}
	checkLedger := func(want int64, postings int64) {
		t.Helper()
		var got struct{ Total, Postings, RefundedMinor int64 }
		err := d.Raw(`
          SELECT COALESCE(sum(l.amount_minor),0) AS total, count(l.id) AS postings,a.refunded_minor
          FROM payment_attempts a JOIN ledger_entries l ON l.purchase_id=a.purchase_id
          WHERE a.purchase_id=? GROUP BY a.refunded_minor
        `, purchase).Scan(&got).Error
		if err != nil || got.Total != want || got.Postings != postings || got.RefundedMinor != 2500-want {
			t.Fatalf("ledger mismatch: %+v %v", got, err)
		}
	}
	checkLedger(2500, 1)
	if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
		t.Fatalf("refund recovery: %v", err)
	}
	event.EventID = uuid.NewString()
	if err := d.AcceptStripeEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
		t.Fatalf("refund redelivery: %v", err)
	}
	checkLedger(1500, 2)
	t.Run("authenticated_late_refund_failure_converges", func(t *testing.T) {
		for _, failureFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("failure_first_%t", failureFirst), func(t *testing.T) {
				tx := d.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				defer tx.Rollback()
				const refundID = "re_fixture_late_failure"
				target := &DB{DB: tx}
				target.SetStripeRefundClassifier(refundFailureFixture{refundBalanceFixture: &refundBalanceFixture{account: account},
					evidence: provider.RefundFailureEvidence{RefundID: refundID, PaymentID: payment, ChargeID: event.ChargeID,
						Currency: "usd", Status: "failed", AmountMinor: 1250,
						Debit:  &provider.SettlementBalance{ID: "txn_fixture_failure_debit", Source: refundID, Category: "refund", Amount: -1250, Currency: "usd", Status: "available"},
						Credit: &provider.SettlementBalance{ID: "txn_fixture_failure_credit", Source: refundID, Type: "refund_failure", Amount: 1250, Currency: "usd", Status: "available"},
					}})
				var history []provider.ProviderEvent
				for _, status := range []string{"succeeded", "failed"} {
					kind := "refund.created"
					if status == "failed" {
						kind = "refund.failed"
					}
					// This fixture uses a fake payment identifier. Raw Stripe signature
					// verification is exercised by TestManagedOrderIndependencePostgres.
					snapshot := event
					snapshot.EventID, snapshot.Type, snapshot.PaymentStatus = uuid.NewString(), kind, status
					snapshot.ProviderID, snapshot.ObjectAmountMinor = refundID, 1250
					history = append(history, snapshot)
				}
				if failureFirst {
					history[0], history[1] = history[1], history[0]
				}
				for _, snapshot := range append(history, history...) {
					if err := target.AcceptStripeEvent(ctx, snapshot); err != nil {
						t.Fatal(err)
					}
					if _, err := target.ProcessStripeInbox(ctx); err != nil {
						t.Fatal(err)
					}
				}
				var got struct {
					State, Refund                           string
					Net, Refunded, Units, Evidence, Credits int64
				}
				if err := tx.Raw(`SELECT p.state,r.state AS refund,a.refunded_minor AS refunded,e.reversed_quantity AS units,
					(SELECT sum(amount_minor) FROM ledger_entries WHERE purchase_id=p.id) AS net,
					(SELECT count(*) FROM stripe_refund_failure_reconciliations x WHERE x.refund_id=r.provider_refund_id) AS evidence,
					(SELECT count(*) FROM ledger_entries WHERE purchase_id=p.id AND source_ref=r.provider_refund_id AND entry_type='refund_failure') AS credits
					FROM purchases p JOIN payment_attempts a ON a.purchase_id=p.id JOIN local_entitlements e ON e.purchase_id=p.id
					JOIN stripe_refunds r ON r.payment_attempt_id=a.id WHERE p.id=? AND r.provider_refund_id=?`, purchase, refundID).Scan(&got).Error; err != nil ||
					got.State != "partially_refunded" || got.Refund != "failed" || got.Net != 1500 || got.Refunded != 1000 || got.Units != 0 || got.Evidence != 1 || got.Credits > 1 {
					t.Fatalf("refund failure did not converge: %+v %v", got, err)
				}
				if (got.Credits == 0) != failureFirst {
					t.Fatalf("duplicate or missing corrective posting: %+v", got)
				}
			})
		}
	})

	event.EventID = uuid.NewString()
	event.ProviderID = "re_quote_final"
	event.ObjectAmountMinor = 1500
	event.PaymentStatus = "pending"
	if err := d.AcceptStripeEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
		t.Fatalf("pending refund: %v", err)
	}
	if seen, err := d.ObservePurchaseQuiescence(ctx, purchase); err != nil || seen.PendingRefunds != 1 || seen.Satisfied() {
		t.Fatalf("pending refund was not reported as unresolved: %+v %v", seen, err)
	}
	checkLedger(1500, 2)
	event.Type, event.PaymentStatus = "refund.updated", "succeeded"
	for range 2 {
		event.EventID = uuid.NewString()
		if err := d.AcceptStripeEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ProcessStripeInbox(ctx); !ok || err != nil {
			t.Fatalf("full refund: %v", err)
		}
	}
	if seen, err := d.ObservePurchaseQuiescence(ctx, purchase); err != nil || seen.PendingRefunds != 0 {
		t.Fatalf("completed refund remains pending: %+v %v", seen, err)
	}
	var local struct {
		Available, Active, Reversed int64
		Reservation                 string
	}
	if err := d.Raw(`
        SELECT s.available,r.status AS reservation,
            count(*) FILTER (WHERE e.reversed_at IS NULL) AS active,
            count(*) FILTER (WHERE e.reversed_at IS NOT NULL) AS reversed
        FROM sandbox_inventory s JOIN inventory_reservations r ON r.purchase_id=?
        JOIN local_entitlements e ON e.purchase_id=r.purchase_id
        WHERE s.merchant_id=? AND s.item_id='service'
        GROUP BY s.available,r.status
    `, purchase, merchant).Scan(&local).Error; err != nil ||
		local.Available != 0 || local.Active != 0 || local.Reversed != 1 || local.Reservation != "consumed" {
		t.Fatalf("unexpected local effects: %+v %v", local, err)
	}
	checkLedger(0, 3)

	observed := captureEvidenceFixture{account: account, charge: provider.CapturedCharge{ID: "ch_quote_fixture",
		Currency: "usd", CapturedMinor: 2500, RefundedMinor: 2500}}
	t.Run("ledger_rejects_offsetting_unbound_postings", func(t *testing.T) {
		tx := d.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		defer tx.Rollback()
		if err := tx.Exec(`INSERT INTO ledger_entries(id,purchase_id,source,source_ref,entry_type,amount_minor,currency,effective_at)
			VALUES (?,?,'stripe','pi_unbound','capture',700,'usd',now()),
			       (?,?,'stripe','re_unbound','refund',-700,'usd',now())`, uuid.NewString(), purchase, uuid.NewString(), purchase).Error; err != nil {
			t.Fatal(err)
		}
		got, err := (&DB{DB: tx}).ReconcileCapturedPurchase(ctx, observed, purchase)
		if err != nil || got.Status != "needs_review" || got.Reason != "provider_ledger_mismatch" || got.LocalNetMinor != 0 {
			t.Fatalf("offsetting orphan postings were not detected: %+v %v", got, err)
		}
	})
	for _, want := range []string{"matched", "needs_review", "unresolved"} {
		if want == "needs_review" {
			observed.charge.RefundedMinor = 2499
		}
		if want == "unresolved" {
			observed.err = context.DeadlineExceeded
		}
		got, err := d.ReconcileCapturedPurchase(ctx, observed, purchase)
		if err != nil || got.Status != want || got.ID == "" {
			t.Fatalf("independent ledger check: %+v %v", got, err)
		}
	}

	adapter := ReferenceCompensation{Database: d}
	if ok, err := d.ProcessCompensation(ctx, lostCompensationResponse{adapter}); !ok || err != nil {
		t.Fatalf("compensation interruption: %v", err)
	}
	if err := d.Exec("UPDATE compensation_jobs SET next_attempt_at=now() WHERE purchase_id=?", purchase).Error; err != nil {
		t.Fatal(err)
	}
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := d.ProcessCompensation(ctx, adapter); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	var receipt struct{ Jobs, Effects int64 }
	if err := d.Raw(`
        SELECT (SELECT count(*) FROM compensation_jobs WHERE purchase_id=? AND state='completed' AND attempts=2) AS jobs,
          (SELECT count(*) FROM reference_compensation_inbox i JOIN reference_external_entitlements e USING (purchase_id)
             WHERE i.purchase_id=? AND e.reversed_at IS NOT NULL) AS effects
    `, purchase, purchase).Scan(&receipt).Error; err != nil || receipt.Jobs != 1 || receipt.Effects != 1 {
		t.Fatalf("compensation evidence: %+v %v", receipt, err)
	}

}

type refundBalanceFixture struct {
	account, payment string
	fail             bool
}

type refundFailureFixture struct {
	*refundBalanceFixture
	evidence provider.RefundFailureEvidence
}

func (f refundFailureFixture) RetrieveRefundFailure(context.Context, string) (provider.RefundFailureEvidence, error) {
	return f.evidence, nil
}

func (f *refundBalanceFixture) AuthenticatedAccount(context.Context) (string, error) {
	return f.account, nil
}
func (f *refundBalanceFixture) RetrieveRefundBalance(_ context.Context, id string) (provider.RefundBalanceEvidence, error) {
	if f.fail {
		return provider.RefundBalanceEvidence{}, context.DeadlineExceeded
	}
	amounts := map[string]int64{"re_release": 700, "re_excess": 801, "re_part1": 700, "re_part2": 100, "re_full": 800}
	category := "refund"
	if id == "re_release" {
		category = "partial_capture_reversal"
	}
	return provider.RefundBalanceEvidence{RefundID: id, PaymentID: f.payment, ChargeID: "ch_partial_fixture", Currency: "usd", BalanceID: "txn_" + id, Category: category, AmountMinor: amounts[id]}, nil
}

type lostCompensationResponse struct{ ReferenceCompensation }

func (a lostCompensationResponse) Applied(ctx context.Context, key, purchase string) (bool, error) {
	applied, err := a.ReferenceCompensation.Applied(ctx, key, purchase)
	if applied && err == nil {
		return false, context.DeadlineExceeded
	}
	return applied, err
}

func (a lostCompensationResponse) Reverse(ctx context.Context, key, purchase string) error {
	if err := a.ReferenceCompensation.Reverse(ctx, key, purchase); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

type captureEvidenceFixture struct {
	account string
	charge  provider.CapturedCharge
	err     error
}

func (f captureEvidenceFixture) AuthenticatedAccount(context.Context) (string, error) {
	return f.account, nil
}
func (f captureEvidenceFixture) RetrieveCapturedCharge(context.Context, string) (provider.CapturedCharge, error) {
	return f.charge, f.err
}

type disputeEvidenceFixture struct {
	account string
	result  provider.DisputeSnapshot
}

func (f disputeEvidenceFixture) AuthenticatedAccount(context.Context) (string, error) {
	return f.account, nil
}
func (f disputeEvidenceFixture) RetrieveDispute(context.Context, string) (provider.DisputeSnapshot, error) {
	return f.result, nil
}
