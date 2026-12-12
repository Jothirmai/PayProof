package db

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/scheduler"
	"intentguard.ai/internal/shrink"
	"intentguard.ai/internal/trace"
)

type workerCounterexample struct {
	Version            int
	Seed               int64
	SkipRecovery       bool
	Steps              []string
	Transitions        []string
	Violation          string
	FailureExplanation string
	ReplayCommand      string
	RegressionPath     string
}

func replayWorkerSchedule(t *testing.T, steps []string, skipRecovery bool) ([]string, string) {
	return replayWorkerScheduleWithPolicy(t, steps, skipRecovery, true)
}

func replayWorkerScheduleWithPolicy(t *testing.T, steps []string, skipRecovery, allowFixtures bool) ([]string, string) {
	t.Helper()
	d, ctx := integrationDB(t, "0001_core.sql", "0004_stripe_inbox_processing.sql", "0005_stripe_lifecycle.sql", "0007_inbox_diagnostics.sql", "0008_stripe_account_binding.sql", "0006_payment_requests.sql", "0009_trusted_quotes.sql", "0010_authorized_payment_effects.sql", "0011_replay_compensation_disputes.sql", "0012_capture_allocation.sql", "0013_provider_reconciliation.sql", "0014_quote_cart_lines.sql", "0015_stripe_delivery_conflicts.sql", "0017_external_fulfillment.sql", "0018_external_fulfillment_observations.sql", "0019_external_fulfillment_recovery.sql", "0020_stripe_duplicate_delivery_count.sql", "0021_reusable_grants.sql", "0022_stripe_capture_recoveries.sql", "0024_approved_payable_components.sql", "0025_approved_cart_seals.sql", "0026_intent_product_limits.sql", "0027_stripe_refund_balance_evidence.sql", "0028_approval_dispatch_expiry.sql", "0029_single_use_capture_consumption.sql", "0030_checkout_creation_state.sql", "0031_payment_evidence_journal.sql", "0032_stripe_lifecycle_evidence.sql", "0033_managed_authorization_evidence.sql", "0034_stripe_transition_causality.sql", "0035_dispatch_transport_provenance.sql", "0036_inventory_cancellation_observation.sql", "0037_compensation_observations.sql", "0038_provisional_grant_authorizations.sql", "0039_fulfillment_authorizations.sql", "0040_checkout_wire_provenance.sql", "0041_stripe_lifecycle_transition_guards.sql", "0042_provider_quiescence_evidence.sql", "0043_guarded_checkout_recovery.sql", "0044_provisional_failure_observations.sql", "0046_stripe_snapshot_redelivery.sql")
	d.allowSandboxFixtures = allowFixtures
	intent, purchase, attempt := uuid.NewString(), uuid.NewString(), uuid.NewString()
	const payment = "pi_worker_replay"
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
          VALUES (?,'test','test','usd',2500,?,'APPROVED',now()+interval '1 hour')`, []any{intent, []byte("test")}},
		{"INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'fixture','pending')", []any{purchase, intent}},
		{`INSERT INTO payment_attempts(id,purchase_id,provider,provider_payment_id,idempotency_key,amount_minor,currency,state)
          VALUES (?,?,'stripe',?,?,2500,'usd','pending')`, []any{attempt, purchase, payment, attempt}},
	} {
		if err := d.Exec(statement.sql, statement.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	digest := sha256.Sum256([]byte("local worker schedule"))
	deliver := func() {
		err := d.AcceptStripeEvent(ctx, provider.ProviderEvent{EventID: "evt_worker_replay", PaymentID: payment,
			Type: "payment_intent.succeeded", PaymentStatus: "succeeded", AmountReceivedMinor: 2500,
			Currency: "usd", Origin: "stripe_sandbox", VerifiedSignature: true, TestMode: true, PayloadDigest: digest[:], ReceivedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
	}
	deliver()
	var transitions []string
	interrupt := errors.New("test rollback")
	for _, step := range steps {
		switch step {
		case "redeliver":
			deliver()
		case "interrupt":
			_, err := d.processStripeInbox(ctx, func(boundary string) error {
				transitions = append(transitions, boundary)
				if boundary == "before_commit" {
					return interrupt
				}
				return nil
			})
			if !errors.Is(err, interrupt) {
				t.Fatalf("expected rollback: %v", err)
			}
		case "compete":
			_, err := d.processStripeInbox(ctx, func(boundary string) error {
				transitions = append(transitions, boundary)
				if boundary != "before_commit" {
					return nil
				}
				deliver()
				if applied, err := d.ProcessStripeInbox(ctx); err != nil || applied {
					t.Fatalf("competing worker acquired locked event: applied=%v err=%v", applied, err)
				}
				transitions = append(transitions, "competing_claim_skipped")
				return interrupt
			})
			if !errors.Is(err, interrupt) {
				t.Fatalf("expected competing transaction rollback: %v", err)
			}
		case "duplicate_effect":
			err := d.Exec(`INSERT INTO business_effects(id,purchase_id,effect_type,effect_key,state)
				VALUES (?,?,'sandbox_receipt','purchase_receipt','completed')`, uuid.NewString(), purchase).Error
			var conflict *pgconn.PgError
			if !errors.As(err, &conflict) || conflict.Code != "23505" {
				t.Fatalf("duplicate effect must fail with a PostgreSQL unique violation: %v", err)
			}
		case "quiesce":
			if !skipRecovery {
				_, err := d.processStripeInbox(ctx, func(boundary string) error {
					transitions = append(transitions, boundary)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		default:
			t.Fatalf("unknown replay step %q", step)
		}
		var observation struct {
			State, Inbox string
			Receipts     int64
		}
		if err := d.Raw(`
          SELECT p.state, i.processing_state AS inbox,
            (SELECT count(*) FROM business_effects WHERE purchase_id=p.id AND effect_type='sandbox_receipt') AS receipts
          FROM purchases p CROSS JOIN inbox i WHERE p.id = ?
        `, purchase).Scan(&observation).Error; err != nil {
			t.Fatal(err)
		}
		transitions = append(transitions, fmt.Sprintf("%s purchase=%s inbox=%s receipts=%d", step, observation.State, observation.Inbox, observation.Receipts))
		observed, err := d.ObservePurchaseQuiescence(ctx, purchase)
		if err != nil {
			t.Fatal(err)
		}
		if observation.Receipts > 1 || (step == "quiesce" && !observed.Satisfied()) {
			return transitions, "LCY-03"
		}
	}
	return transitions, ""
}

func TestSameEventConcurrencyPostgres(t *testing.T) {
	const seed = 18
	scenario := scheduler.Scenario{
		Steps: []scheduler.Step{
			{ID: "redeliver", Kind: scheduler.StepKindDeliver},
			{ID: "compete", Kind: scheduler.StepKindDeliver},
		},
		Execute: func(steps []scheduler.Step) (scheduler.Trace, error) {
			ordered := []string{steps[0].ID, steps[1].ID, "quiesce", "duplicate_effect"}
			transitions, violation := replayWorkerSchedule(t, ordered, false)
			t.Logf("seed=%d schedule=%v transitions=%v", seed, ordered, transitions)
			if violation != "" || !slices.Contains(transitions, "competing_claim_skipped") {
				return scheduler.Trace{}, fmt.Errorf("same-event recovery failed: %s", violation)
			}
			return scheduler.Trace{}, nil
		},
	}
	runs, err := scheduler.NewScheduler(2, 0, seed).Explore(scenario)
	if err != nil || len(runs) != 2 {
		t.Fatalf("expected both bounded schedules: %d %v", len(runs), err)
	}
}

func TestWorkerCounterexamplePostgres(t *testing.T) {
	if os.Getenv("INTENTGUARD_QUEUE_TEST") != "1" {
		t.Skip("requires PostgreSQL")
	}
	if filename := os.Getenv("INTENTGUARD_WORKER_REPLAY"); filename != "" {
		raw, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		var artifact workerCounterexample
		if err := json.Unmarshal(raw, &artifact); err != nil {
			t.Fatal(err)
		}
		transitions, violation := replayWorkerSchedule(t, artifact.Steps, artifact.SkipRecovery)
		if artifact.Version != 1 || violation == "" || violation != artifact.Violation {
			t.Fatalf("artifact did not reproduce: %v", transitions)
		}
		t.Logf("seed=%d violation=%s transitions=%v", artifact.Seed, violation, transitions)
		return
	}
	const seed = 42
	for _, skipRecovery := range []bool{false, true} {
		scenario := scheduler.Scenario{
			Steps: []scheduler.Step{{ID: "interrupt"}, {ID: "redeliver"}, {ID: "quiesce", DependencyIDs: []string{"interrupt", "redeliver"}}},
			Execute: func(steps []scheduler.Step) (scheduler.Trace, error) {
				ids := make([]string, len(steps))
				for i, step := range steps {
					ids[i] = step.ID
				}
				_, violation := replayWorkerSchedule(t, ids, skipRecovery)
				return scheduler.Trace{FailureFingerprint: violation}, nil
			},
		}
		runs, err := scheduler.NewScheduler(2, 0, seed).Explore(scenario)
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range runs {
			if run.Trace.FailureFingerprint == "" {
				if skipRecovery {
					t.Fatal("negative-control failure was not detected")
				}
				continue
			}
			var candidate []trace.Event
			for _, step := range run.Schedule {
				candidate = append(candidate, trace.Event{EventType: step.ID, Seq: int64(len(candidate) + 1)})
			}
			stepsOf := func(events []trace.Event) []string {
				steps := make([]string, len(events))
				for i, event := range events {
					steps[i] = event.EventType
				}
				return steps
			}
			minimized, err := shrink.NewShrinker().Minimize(candidate, func(events []trace.Event) bool {
				steps := stepsOf(events)
				if skipRecovery && !slices.Contains(steps, "interrupt") {
					return false
				}
				_, violation := replayWorkerSchedule(t, steps, skipRecovery)
				return violation == run.Trace.FailureFingerprint
			}, run.Trace.FailureFingerprint)
			if err != nil {
				t.Fatal(err)
			}
			steps := stepsOf(minimized)
			transitions, violation := replayWorkerSchedule(t, steps, skipRecovery)
			artifact := workerCounterexample{Version: 1, Seed: seed, SkipRecovery: skipRecovery, Steps: steps, Transitions: transitions, Violation: violation}
			if dir := os.Getenv("INTENTGUARD_WORKER_ARTIFACT_DIR"); dir != "" {
				label := "worker-failure"
				if skipRecovery {
					label = "worker-negative-control"
				}
				artifact.FailureExplanation = "At quiescence the worker did not converge to one committed local receipt and a processed inbox row, or duplicated a receipt."
				artifact.ReplayCommand = fmt.Sprintf(`$env:INTENTGUARD_WORKER_REPLAY = (Resolve-Path 'out/worker-counterexamples/%s.json').Path; go test -count=1 -v -run '^TestWorkerCounterexamplePostgres$' ./internal/db`, label)
				artifact.RegressionPath = label + "_test.go.txt"
				raw, err := json.MarshalIndent(artifact, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, label+".json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
				regression := fmt.Sprintf(`package db
import "testing"
func TestGeneratedWorkerCounterexamplePostgres(t *testing.T) {
    transitions, violation := replayWorkerSchedule(t, %#v, false)
    if violation != "" { t.Fatalf("%%s: %%v", violation, transitions) }
}
`, steps)
				if err := os.WriteFile(filepath.Join(dir, label+"_test.go.txt"), []byte(regression), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("seed=%d injected_skip_recovery=%v violation=%s transitions=%v", seed, skipRecovery, violation, transitions)
			if !skipRecovery {
				t.Fatal("actual worker regression")
			}
			if _, violation := replayWorkerSchedule(t, steps, false); violation != "" {
				t.Fatal("minimized regression failed with recovery enabled")
			}
			break
		}
	}
}

func TestUnmanagedStripeFulfillmentRejectedPostgres(t *testing.T) {
	transitions, violation := replayWorkerScheduleWithPolicy(t, []string{"quiesce"}, false, false)
	if violation != "LCY-03" || !slices.Contains(transitions, "quiesce purchase=pending inbox=needs_review receipts=0") {
		t.Fatalf("unmanaged payment must stay in review without a receipt: %s %v", violation, transitions)
	}
}
