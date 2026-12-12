package scheduler

import (
	"reflect"
	"strings"
	"testing"
)

func TestFulfillmentExplorationAndCounterexample(t *testing.T) {
	model := FulfillmentModel{}
	runs, err := NewScheduler(100, 1, 42).Explore(model.Scenario())
	if err != nil || len(runs) != 18 {
		t.Fatalf("runs=%d err=%v", len(runs), err)
	}
	for _, run := range runs {
		if run.Trace.FailureFingerprint != "" || run.Trace.StateDigest != runs[0].Trace.StateDigest {
			t.Fatalf("schedules did not converge: %+v", run)
		}
	}
	repeated, err := NewScheduler(100, 1, 42).Explore(model.Scenario())
	if err != nil || !reflect.DeepEqual(runs, repeated) {
		t.Fatal("seeded exploration differs")
	}

	mutant := FulfillmentModel{LoseReceipt: true}
	failing, err := NewScheduler(100, 1, 42).Explore(mutant.Scenario())
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range failing {
		if run.Trace.FailureFingerprint == "" {
			continue
		}
		artifact, err := mutant.Minimize(run)
		if err != nil || len(artifact.Steps) != 2 || artifact.Violation.InvariantID != "LCY-03" {
			t.Fatalf("unexpected minimized trace: %+v, %v", artifact, err)
		}
		for range 10 {
			replayed, violation, err := mutant.Replay(artifact.Steps)
			if err != nil || violation == nil || !reflect.DeepEqual(replayed, artifact.Transitions) {
				t.Fatal("minimized trace is not reproducible")
			}
		}
		_, violation, err := model.Replay(artifact.Steps)
		if err != nil || violation != nil {
			t.Fatal("fixed model failed the regression")
		}
		return
	}
	t.Fatal("mutation did not produce a counterexample")
}

func TestConcurrentFulfillmentModel(t *testing.T) {
	mutant := FulfillmentModel{UnsafeReadThenWrite: true}
	runs, err := NewScheduler(100, 0, 42).Explore(mutant.ConcurrentScenario())
	if err != nil || len(runs) != 6 {
		t.Fatalf("interleavings=%d error=%v", len(runs), err)
	}
	failures := 0
	for _, run := range runs {
		_, violation, err := (FulfillmentModel{}).Replay(run.Schedule)
		if err != nil || violation != nil {
			t.Fatalf("fixed model: %+v %v", violation, err)
		}
		if run.Trace.FailureFingerprint == "" {
			continue
		}
		failures++
		witness, err := mutant.Minimize(run)
		if err != nil || !strings.Contains(witness.Fingerprint, "duplicate receipts") || len(witness.Steps) != 5 {
			t.Fatalf("witness must keep both reads, both writes, and quiescence: %+v %v", witness, err)
		}
	}
	if failures != 4 {
		t.Fatalf("expected four racy interleavings, got %d", failures)
	}
}
