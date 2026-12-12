package db

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/reconcile"
)

func integrationDB(t *testing.T, migrations ...string) (*DB, context.Context) {
	t.Helper()
	if os.Getenv("INTENTGUARD_QUEUE_TEST") != "1" {
		t.Skip("requires a dedicated PostgreSQL test database")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	admin, err := New(cfg)
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	t.Cleanup(func() { admin.Close() })
	schema := "ig_dbtest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := admin.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
	})
	dsn := cfg.Database.DSN
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("invalid test database URL")
		}
		q := parsed.Query()
		q.Set("search_path", schema)
		parsed.RawQuery = q.Encode()
		cfg.Database.DSN = parsed.String()
	} else {
		cfg.Database.DSN += " search_path=" + schema
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatal("could not open isolated test schema")
	}
	d.allowSandboxFixtures = true
	t.Cleanup(func() { d.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	pool, err := d.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range migrations {
		data, err := os.ReadFile("../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.ExecContext(ctx, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	return d, ctx
}

func TestDurableWebhookInboxPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0001_core.sql", "0004_stripe_inbox_processing.sql", "0005_stripe_lifecycle.sql", "0007_inbox_diagnostics.sql", "0008_stripe_account_binding.sql", "0006_payment_requests.sql", "0009_trusted_quotes.sql", "0010_authorized_payment_effects.sql", "0011_replay_compensation_disputes.sql", "0012_capture_allocation.sql", "0013_provider_reconciliation.sql", "0014_quote_cart_lines.sql", "0015_stripe_delivery_conflicts.sql", "0017_external_fulfillment.sql", "0018_external_fulfillment_observations.sql", "0019_external_fulfillment_recovery.sql", "0020_stripe_duplicate_delivery_count.sql", "0021_reusable_grants.sql", "0022_stripe_capture_recoveries.sql", "0024_approved_payable_components.sql", "0025_approved_cart_seals.sql", "0026_intent_product_limits.sql", "0027_stripe_refund_balance_evidence.sql", "0028_approval_dispatch_expiry.sql", "0029_single_use_capture_consumption.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0032_stripe_lifecycle_evidence.sql", "0033_managed_authorization_evidence.sql", "0034_stripe_transition_causality.sql", "0035_dispatch_transport_provenance.sql", "0036_inventory_cancellation_observation.sql", "0037_compensation_observations.sql", "0038_provisional_grant_authorizations.sql", "0039_fulfillment_authorizations.sql", "0040_checkout_wire_provenance.sql", "0041_stripe_lifecycle_transition_guards.sql", "0042_provider_quiescence_evidence.sql", "0043_guarded_checkout_recovery.sql", "0044_provisional_failure_observations.sql", "0046_stripe_snapshot_redelivery.sql")
	eventID := "evt_integration_" + uuid.NewString()
	digest := sha256.Sum256([]byte("synthetic integration evidence"))
	event := provider.ProviderEvent{EventID: eventID, PaymentID: "pi_integration",
		Origin: "stripe_sandbox", TestMode: true, ReceivedAt: time.Now(), PayloadDigest: digest[:]}
	if err := d.AcceptStripeEvent(ctx, event); err == nil {
		t.Fatal("accepted unverified event")
	}
	var count int64
	if err := d.Table("provider_events").Where("provider_event_id = ?", eventID).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unverified event left %d evidence rows: %v", count, err)
	}
	secret := "whsec_local_postgres_fixture"
	verifier, err := stripe.NewWebhookVerifier(secret, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	body := []byte(fmt.Sprintf(`{"id":%q,"object":"event","type":"payment_intent.succeeded","created":%d,"livemode":false,"data":{"object":{"id":"pi_integration","object":"payment_intent","status":"succeeded","amount_received":2500,"currency":"usd"}}}`, eventID, now))
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%d.", now)
	mac.Write(body)
	signature := fmt.Sprintf("t=%d,v1=%x", now, mac.Sum(nil))
	// First delivery commits. The harness discards the acknowledgment and retries.
	verified, err := verifier.VerifyAndDecodeWebhook(body, signature)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AcceptStripeEvent(ctx, verified); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			event, err := verifier.VerifyAndDecodeWebhook(body, signature)
			if err != nil {
				t.Error(err)
				return
			}
			if err := d.AcceptStripeEvent(ctx, event); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if err := d.Table("provider_events AS e").Joins("JOIN inbox AS i ON i.provider_event_id = e.id").
		Where("e.provider = 'stripe' AND e.provider_event_id = ? AND i.processing_state = 'queued'", eventID).
		Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("got %d durable inbox entries, want 1: %v", count, err)
	}
	if err := d.Raw("SELECT duplicate_deliveries FROM provider_events WHERE provider_event_id=?", eventID).Scan(&count).Error; err != nil || count != 32 {
		t.Fatalf("got %d authenticated duplicate deliveries, want 32: %v", count, err)
	}
	redelivery := append([]byte("{\n\"pending_webhooks\": 2,\n"), body[1:]...)
	redeliveryMAC := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(redeliveryMAC, "%d.", now)
	redeliveryMAC.Write(redelivery)
	equivalent, err := verifier.VerifyAndDecodeWebhook(redelivery, fmt.Sprintf("t=%d,v1=%x", now, redeliveryMAC.Sum(nil)))
	if err != nil || bytes.Equal(equivalent.PayloadDigest, verified.PayloadDigest) || !bytes.Equal(equivalent.SnapshotDigest, verified.SnapshotDigest) {
		t.Fatalf("expected equivalent authenticated snapshots with different bytes: %v", err)
	}
	if err := d.AcceptStripeEvent(ctx, equivalent); err != nil {
		t.Fatalf("equivalent redelivery was rejected: %v", err)
	}
	if err := d.Raw(`SELECT count(*) FROM stripe_equivalent_deliveries v JOIN provider_events p ON p.id=v.provider_event_id
		WHERE p.provider_event_id=? AND p.payload_digest=? AND v.received_digest=? AND p.duplicate_deliveries=33`,
		eventID, verified.PayloadDigest, equivalent.PayloadDigest).Scan(&count).Error; err != nil || count != 1 {
		t.Fatalf("equivalent redelivery or its original digest was lost: %d %v", count, err)
	}
	changed := []byte(strings.Replace(string(body), `"amount_received":2500`, `"amount_received":2501`, 1))
	changedMAC := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(changedMAC, "%d.", now)
	changedMAC.Write(changed)
	conflicting, err := verifier.VerifyAndDecodeWebhook(changed, fmt.Sprintf("t=%d,v1=%x", now, changedMAC.Sum(nil)))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := d.AcceptStripeEvent(ctx, conflicting); !errors.Is(err, ErrStripeEventConflict) {
			t.Fatalf("conflicting event: %v", err)
		}
	}
	if err := d.Table("stripe_delivery_conflicts").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("conflict evidence: %d %v", count, err)
	}
	var amount int64
	if err := d.Raw("SELECT amount_received_minor FROM provider_events WHERE provider_event_id=?", eventID).Scan(&amount).Error; err != nil || amount != 2500 {
		t.Fatalf("conflicting event overwrote original: %d %v", amount, err)
	}

}

func TestWorkerRollbackRecoveryPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0002_reconciliation_jobs.sql")
	id, err := d.EnqueueReconciliation(ctx, reconcile.Evidence{PurchaseID: "recovery-test", AsOf: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Exec("DELETE FROM reconciliation_jobs WHERE id = ?", id).Error; err != nil {
			t.Error(err)
		}
	})
	interrupted := d.WithContext(ctx).Begin()
	if interrupted.Error != nil {
		t.Fatal(interrupted.Error)
	}
	defer interrupted.Rollback()
	var locked reconciliationJob
	if err := interrupted.Table("reconciliation_jobs").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ?", id).Take(&locked).Error; err != nil {
		t.Fatal(err)
	}
	if err := interrupted.Table("reconciliation_jobs").Where("id = ?", id).Update("status", "completed").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := d.ProcessReconciliation(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := d.ReconciliationStatus(ctx, id)
	if err != nil || status.Status != "queued" {
		t.Fatalf("job status while interrupted transaction holds lock: %+v, %v", status, err)
	}
	if err := interrupted.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	processed, err := d.ProcessReconciliation(ctx)
	if err != nil || !processed {
		t.Fatalf("job should be processed after rollback: %v, %v", processed, err)
	}
	status, err = d.ReconciliationStatus(ctx, id)
	if err != nil || status.Status != "completed" || len(status.Result) == 0 {
		t.Fatalf("job should have a durable result: %+v, %v", status, err)
	}
}

func TestStripeFulfillmentPostgres(t *testing.T) {
	d, ctx := integrationDB(t, "0001_core.sql", "0004_stripe_inbox_processing.sql", "0005_stripe_lifecycle.sql", "0007_inbox_diagnostics.sql", "0008_stripe_account_binding.sql", "0006_payment_requests.sql", "0009_trusted_quotes.sql", "0010_authorized_payment_effects.sql", "0011_replay_compensation_disputes.sql", "0012_capture_allocation.sql", "0013_provider_reconciliation.sql", "0014_quote_cart_lines.sql", "0015_stripe_delivery_conflicts.sql", "0017_external_fulfillment.sql", "0018_external_fulfillment_observations.sql", "0019_external_fulfillment_recovery.sql", "0020_stripe_duplicate_delivery_count.sql", "0021_reusable_grants.sql", "0022_stripe_capture_recoveries.sql", "0024_approved_payable_components.sql", "0025_approved_cart_seals.sql", "0026_intent_product_limits.sql", "0027_stripe_refund_balance_evidence.sql", "0028_approval_dispatch_expiry.sql", "0029_single_use_capture_consumption.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0032_stripe_lifecycle_evidence.sql", "0033_managed_authorization_evidence.sql", "0034_stripe_transition_causality.sql", "0035_dispatch_transport_provenance.sql", "0036_inventory_cancellation_observation.sql", "0037_compensation_observations.sql", "0038_provisional_grant_authorizations.sql", "0039_fulfillment_authorizations.sql", "0040_checkout_wire_provenance.sql", "0041_stripe_lifecycle_transition_guards.sql", "0042_provider_quiescence_evidence.sql", "0043_guarded_checkout_recovery.sql", "0044_provisional_failure_observations.sql", "0046_stripe_snapshot_redelivery.sql")
	intentID, purchaseID, attemptID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	paymentID := "pi_" + uuid.NewString()
	if err := d.Exec(`
        INSERT INTO intents(id, agent_id, merchant_id, currency, max_total_minor, cart_digest, status, expires_at)
        VALUES (?, 'session', 'merchant', 'usd', 3000, ?, 'APPROVED', now() + interval '1 hour')
    `, intentID, []byte("fixture")).Error; err != nil {
		t.Fatal(err)
	}
	defer d.Exec("DELETE FROM intents WHERE id = ?", intentID)
	if err := d.Exec("INSERT INTO purchases (id, intent_id, merchant_order_ref, state) VALUES (?, ?, 'order', 'pending')", purchaseID, intentID).Error; err != nil {
		t.Fatal(err)
	}
	defer d.Exec("DELETE FROM purchases WHERE id = ?", purchaseID)
	defer d.Exec("DELETE FROM business_effects WHERE purchase_id = ?", purchaseID)
	if err := d.Exec(`
        INSERT INTO payment_attempts (id, purchase_id, provider, provider_payment_id, idempotency_key, amount_minor, currency, state)
        VALUES (?, ?, 'stripe', ?, ?, 2500, 'usd', 'pending')
    `, attemptID, purchaseID, paymentID, attemptID).Error; err != nil {
		t.Fatal(err)
	}
	defer d.Exec("DELETE FROM payment_attempts WHERE id = ?", attemptID)
	defer d.Exec("DELETE FROM provider_events WHERE provider_payment_id = ?", paymentID)
	defer d.Exec("DELETE FROM inbox WHERE provider_event_id IN (SELECT id FROM provider_events WHERE provider_payment_id = ?)", paymentID)

	digest := sha256.Sum256([]byte(paymentID))
	for _, amount := range []int64{2400, 2500, 2500} {
		err := d.AcceptStripeEvent(ctx, provider.ProviderEvent{
			EventID: "evt_" + uuid.NewString(), PaymentID: paymentID, Type: "payment_intent.succeeded",
			PaymentStatus: "succeeded", AmountReceivedMinor: amount, Currency: "usd",
			Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true,
			PayloadDigest: digest[:], ReceivedAt: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var workers sync.WaitGroup
	for range 32 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := d.ProcessStripeInbox(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	for state, want := range map[string]int64{"needs_review": 1, "processed": 2} {
		var count int64
		err := d.Table("inbox AS i").Joins("JOIN provider_events AS e ON e.id = i.provider_event_id").
			Where("e.provider_payment_id = ? AND i.processing_state = ?", paymentID, state).Count(&count).Error
		if err != nil || count != want {
			t.Fatalf("%s entries=%d, want %d: %v", state, count, want, err)
		}
	}
	var count int64
	if err := d.Table("business_effects").Where("purchase_id = ? AND state = 'completed'", purchaseID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("expected one local fulfillment receipt, got %d: %v", count, err)
	}
}
