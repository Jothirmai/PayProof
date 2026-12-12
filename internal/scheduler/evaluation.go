package scheduler

import (
	"context"
	"errors"
	"math/rand"
	"runtime"
	"strings"
	"time"
)

type Evaluation struct {
	Origin string           `json:"origin"`
	Seed   int64            `json:"seed"`
	Trials int              `json:"control_trials_per_case"`
	Go     string           `json:"go_version"`
	Cases  []EvaluationCase `json:"cases"`
}

type EvaluationCase struct {
	Name           string               `json:"case"`
	Enumerated     int                  `json:"enumerated_schedules"`
	FalsePositives int                  `json:"control_false_positives"`
	Baseline       []ScheduleExperiment `json:"strategies"`
	WitnessSteps   int                  `json:"minimized_steps"`
	OriginalSteps  int                  `json:"original_steps"`
	Reproduced     int                  `json:"reproduced_of_10"`
}

type ScheduleExperiment struct {
	Strategy       string   `json:"strategy"`
	Budget         int      `json:"schedule_budget"`
	Attempted      int      `json:"attempted"`
	FirstViolation int      `json:"first_violation_attempt,omitempty"`
	ElapsedMS      *float64 `json:"time_to_first_violation_ms,omitempty"`
}

// EvaluateFixtures compares local schedules on a common replay budget. The
// random strategy samples from the same finite corpus, with replacement.
// Enumeration time is excluded from the per-strategy replay timings.
func EvaluateFixtures(ctx context.Context, seed int64, trials int) (Evaluation, error) {
	if trials < 1 || trials > 10000 {
		return Evaluation{}, errors.New("control trials must be between 1 and 10000")
	}
	out := Evaluation{Origin: "local_seeded_models", Seed: seed, Trials: trials, Go: runtime.Version()}
	rng := rand.New(rand.NewSource(seed))
	for _, fixture := range []struct {
		name    string
		mutant  FulfillmentModel
		control Scenario
	}{
		{"lost_receipt", FulfillmentModel{LoseReceipt: true}, (FulfillmentModel{}).Scenario()},
		{"duplicate_receipt", FulfillmentModel{UnsafeReadThenWrite: true}, (FulfillmentModel{}).ConcurrentScenario()},
	} {
		runs, err := NewScheduler(100, 1, seed).ExploreContext(ctx, fixture.control)
		if err != nil || len(runs) == 0 {
			return Evaluation{}, errors.New("could not enumerate the local control corpus")
		}
		result := EvaluationCase{Name: fixture.name, Enumerated: len(runs)}
		for range trials {
			if err := ctx.Err(); err != nil {
				return Evaluation{}, err
			}
			_, violation, err := (FulfillmentModel{}).Replay(runs[rng.Intn(len(runs))].Schedule)
			if err != nil {
				return Evaluation{}, err
			}
			if violation != nil {
				result.FalsePositives++
			}
		}
		var baseline int
		for i, run := range runs {
			var order []string
			for _, step := range run.Schedule {
				order = append(order, step.ID)
			}
			switch strings.Join(order, ",") {
			case "read-a,write-a,read-b,write-b,quiesce", "success,stale-failure,refund,quiesce":
				if run.Schedule[0].Fault == "none" {
					baseline = i
				}
			}
		}
		for _, strategy := range []struct {
			name  string
			index func(int) int
		}{
			{"ordinary_serial_check", func(int) int { return baseline }},
			{"seeded_random_replay", func(int) int { return rng.Intn(len(runs)) }},
			{"systematic_exploration", func(i int) int { return i }},
		} {
			experiment := ScheduleExperiment{Strategy: strategy.name, Budget: len(runs)}
			started := time.Now()
			for i := range experiment.Budget {
				if err := ctx.Err(); err != nil {
					return Evaluation{}, err
				}
				experiment.Attempted++
				run := runs[strategy.index(i)]
				_, violation, err := fixture.mutant.Replay(run.Schedule)
				if err != nil {
					return Evaluation{}, err
				}
				if violation == nil {
					continue
				}
				elapsed := float64(time.Since(started).Nanoseconds()) / float64(time.Millisecond)
				experiment.FirstViolation, experiment.ElapsedMS = i+1, &elapsed
				if strategy.name == "systematic_exploration" {
					run.Trace.FailureFingerprint = FulfillmentFingerprint(*violation)
					witness, err := fixture.mutant.Minimize(run)
					if err != nil {
						return Evaluation{}, err
					}
					result.WitnessSteps, result.OriginalSteps = len(witness.Steps), witness.OriginalSteps
					for range 10 {
						_, observed, err := fixture.mutant.Replay(witness.Steps)
						if err == nil && observed != nil && FulfillmentFingerprint(*observed) == witness.Fingerprint {
							result.Reproduced++
						}
					}
				}
				break
			}
			result.Baseline = append(result.Baseline, experiment)
		}
		out.Cases = append(out.Cases, result)
	}
	return out, nil
}
