package stripeintegration

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// The operator runs Stripe's resend against the registered sandbox endpoint
// once the test reports its baseline. The test never signs a synthetic resend.
func TestSandboxManagedWebhookRedelivery(t *testing.T) {
	database, _ := openManagedSandbox(t, "INTENTGUARD_STRIPE_REDELIVERY_SMOKE")
	eventID := os.Getenv("INTENTGUARD_STRIPE_REDELIVERY_EVENT")
	if !strings.HasPrefix(eventID, "evt_") {
		t.Fatal("set INTENTGUARD_STRIPE_REDELIVERY_EVENT to a processed managed sandbox event ID")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	type observation struct {
		DuplicateDeliveries, AttemptCount, Receipts, Ledger, Entitlements, Jobs, Conflicts int64
		State                                                                              string
	}
	read := func() observation {
		var row observation
		r := database.WithContext(ctx).Raw(`SELECT e.duplicate_deliveries,i.attempt_count,i.processing_state AS state,
			(SELECT count(*) FROM business_effects WHERE purchase_id=a.purchase_id) AS receipts,
			(SELECT count(*) FROM ledger_entries WHERE purchase_id=a.purchase_id) AS ledger,
			(SELECT count(*) FROM local_entitlement_items WHERE purchase_id=a.purchase_id) AS entitlements,
			(SELECT count(*) FROM external_fulfillment_jobs WHERE purchase_id=a.purchase_id) AS jobs,
			(SELECT count(*) FROM stripe_delivery_conflicts WHERE provider_event_id=e.id) AS conflicts
			FROM provider_events e JOIN inbox i ON i.provider_event_id=e.id
			JOIN payment_attempts a ON a.provider=e.provider AND a.provider_payment_id=e.provider_payment_id
			JOIN approved_quotes q ON q.purchase_id=a.purchase_id
			WHERE e.provider='stripe' AND e.origin='stripe_sandbox' AND e.verified_signature AND e.provider_event_id=?`, eventID).Scan(&row)
		if r.Error != nil || r.RowsAffected != 1 {
			t.Fatal("could not read exactly one processed managed sandbox event")
		}
		return row
	}
	baseline := read()
	if baseline.State != "processed" || baseline.AttemptCount < 1 {
		t.Fatal("event must already be processed before starting redelivery verification")
	}
	t.Log("Baseline recorded. Resend the designated event now using its registered Stripe sandbox endpoint.")
	waitSandboxEvidence(t, ctx, "signed Stripe redelivery", func() bool {
		current := read()
		delivered := current.DuplicateDeliveries > baseline.DuplicateDeliveries
		current.DuplicateDeliveries = baseline.DuplicateDeliveries
		if current != baseline {
			t.Fatalf("redelivery changed durable application, conflict, or effect evidence: before=%+v after=%+v", baseline, current)
		}
		return delivered
	})
}
