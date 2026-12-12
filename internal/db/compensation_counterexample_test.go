package db

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	"intentguard.ai/internal/scheduler"
	"intentguard.ai/internal/shrink"
	"intentguard.ai/internal/trace"
)

func replayCompensationSchedule(t *testing.T, steps []string, skipRecovery bool) ([]string, string) {
	t.Helper()
	d, ctx := integrationDB(t, "0001_core.sql", "0008_stripe_account_binding.sql", "0009_trusted_quotes.sql", "0010_authorized_payment_effects.sql",
		"0011_replay_compensation_disputes.sql", "0028_approval_dispatch_expiry.sql", "0037_compensation_observations.sql", "0038_provisional_grant_authorizations.sql")
	intent, purchase := uuid.NewString(), uuid.NewString()
	if err := d.Exec(`
        INSERT INTO intents(id,agent_id,merchant_id,currency,max_total_minor,cart_digest,status,expires_at)
        VALUES (?,'fixture','fixture','usd',1,?,'APPROVED',now()+interval '1 hour')
    `, intent, []byte("fixture")).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("INSERT INTO purchases(id,intent_id,merchant_order_ref,state) VALUES (?,?,'fixture','payment_failed')", purchase, intent).Error; err != nil {
		t.Fatal(err)
	}
	if err := d.Exec("INSERT INTO reference_external_entitlements(purchase_id) VALUES (?)", purchase).Error; err != nil {
		t.Fatal(err)
	}
	if err := enqueueCompensation(d.DB, purchase); err != nil {
		t.Fatal(err)
	}
	reference := ReferenceCompensation{Database: d}
	var transitions []string
	for _, step := range steps {
		switch step {
		case "duplicate":
			if err := enqueueCompensation(d.DB, purchase); err != nil {
				t.Fatal(err)
			}
		case "lost_response":
			if ok, err := d.ProcessCompensation(ctx, lostCompensationResponse{reference}); !ok || err != nil {
				t.Fatalf("ambiguous adapter dispatch: %v", err)
			}
			transitions = append(transitions, "adapter_commit_before_lost_response")
		case "quiesce":
			if !skipRecovery {
				if err := d.Exec("UPDATE compensation_jobs SET next_attempt_at=clock_timestamp() WHERE purchase_id=?", purchase).Error; err != nil {
					t.Fatal(err)
				}
				if _, err := d.ProcessCompensation(ctx, reference); err != nil {
					t.Fatal(err)
				}
			}
		default:
			t.Fatalf("unknown compensation step %q", step)
		}
		var state struct {
			Status  string
			Effects int64
		}
		if err := d.Raw(`
            SELECT j.state AS status,(SELECT count(*) FROM reference_compensation_inbox WHERE purchase_id=?) AS effects
            FROM compensation_jobs j WHERE j.purchase_id=?
        `, purchase, purchase).Scan(&state).Error; err != nil {
			t.Fatal(err)
		}
		transitions = append(transitions, fmt.Sprintf("%s outbox=%s effects=%d", step, state.Status, state.Effects))
		if state.Effects > 1 || (step == "quiesce" && (state.Status != "completed" || state.Effects != 1)) {
			return transitions, "LCY-09"
		}
	}
	return transitions, ""
}

func TestCompensationCounterexamplePostgres(t *testing.T) {
	if os.Getenv("INTENTGUARD_QUEUE_TEST") != "1" {
		t.Skip("requires PostgreSQL")
	}
	if path := os.Getenv("INTENTGUARD_COMPENSATION_REPLAY"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var artifact workerCounterexample
		if err := json.Unmarshal(raw, &artifact); err != nil {
			t.Fatal(err)
		}
		transitions, violation := replayCompensationSchedule(t, artifact.Steps, artifact.SkipRecovery)
		if artifact.Version != 1 || violation != "LCY-09" || !slices.Equal(transitions, artifact.Transitions) {
			t.Fatalf("compensation replay diverged: %v", transitions)
		}
		t.Logf("seed=%d %s %v", artifact.Seed, violation, transitions)
		return
	}
	const seed = 43
	scenario := scheduler.Scenario{Steps: []scheduler.Step{
		{ID: "duplicate"}, {ID: "lost_response"}, {ID: "quiesce", DependencyIDs: []string{"duplicate", "lost_response"}},
	}, Execute: func(steps []scheduler.Step) (scheduler.Trace, error) {
		ids := make([]string, len(steps))
		for i, step := range steps {
			ids[i] = step.ID
		}
		observed, violation := replayCompensationSchedule(t, ids, false)
		if violation != "" {
			return scheduler.Trace{}, fmt.Errorf("%s: %v", violation, observed)
		}
		return scheduler.Trace{}, nil
	}}
	runs, err := scheduler.NewScheduler(2, 0, seed).Explore(scenario)
	if err != nil || len(runs) != 2 {
		t.Fatalf("compensation exploration: %d %v", len(runs), err)
	}
	input := []trace.Event{{Seq: 1, EventType: "duplicate"}, {Seq: 2, EventType: "lost_response"}, {Seq: 3, EventType: "quiesce"}}
	ids := func(events []trace.Event) []string {
		out := make([]string, len(events))
		for i, event := range events {
			out[i] = event.EventType
		}
		return out
	}
	minimal, err := shrink.NewShrinker().Minimize(input, func(events []trace.Event) bool {
		steps := ids(events)
		if !slices.Contains(steps, "lost_response") {
			return false
		}
		_, violation := replayCompensationSchedule(t, steps, true)
		return violation == "LCY-09"
	}, "LCY-09")
	if err != nil {
		t.Fatal(err)
	}
	steps := ids(minimal)
	transitions, violation := replayCompensationSchedule(t, steps, true)
	if artifactDir := os.Getenv("INTENTGUARD_WORKER_ARTIFACT_DIR"); artifactDir != "" {
		artifact := workerCounterexample{Version: 1, Seed: seed, SkipRecovery: true, Steps: steps, Transitions: transitions, Violation: violation,
			FailureExplanation: "The reference adapter committed the reversal, but a deliberately disabled retry left its outbox unresolved.",
			ReplayCommand:      `$env:INTENTGUARD_COMPENSATION_REPLAY = (Resolve-Path 'out/worker-counterexamples/compensation-negative-control.json').Path; go test -count=1 -v -run '^TestCompensationCounterexamplePostgres$' ./internal/db`,
			RegressionPath:     "compensation-negative-control_test.go.txt"}
		raw, err := json.MarshalIndent(artifact, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(artifactDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(artifactDir, "compensation-negative-control.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		source := fmt.Sprintf(`package db
import "testing"
func TestGeneratedCompensationCounterexamplePostgres(t *testing.T) {
    transitions, violation := replayCompensationSchedule(t, %#v, false)
    if violation != "" { t.Fatalf("%%s: %%v", violation, transitions) }
}
`, steps)
		if err := os.WriteFile(filepath.Join(artifactDir, artifact.RegressionPath), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if observed, violation := replayCompensationSchedule(t, steps, false); violation != "" {
		t.Fatalf("fixed worker failed: %v", observed)
	}
}
