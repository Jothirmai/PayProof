package scheduler

import (
	"context"
	"fmt"
	"math/rand"
	"sort"

	"intentguard.ai/internal/faults"
	"intentguard.ai/internal/trace"
)

// StepKind is the kind of scheduling step.
type StepKind string

const (
	StepKindDeliver           StepKind = "deliver"
	StepKindDeliverDup        StepKind = "deliver_dup"
	StepKindDeliverConcurrent StepKind = "deliver_concurrent"
	StepKindDelay             StepKind = "delay"
	StepKindDrop              StepKind = "drop"
	StepKindCrash             StepKind = "crash"
	StepKindTimeout           StepKind = "timeout"
	StepKindQuiesce           StepKind = "quiesce"
)

// Step represents a single scheduling action (B6).
type Step struct {
	ID             string
	Kind           StepKind
	Actor          string
	DependencyIDs  []string
	InputRef       string
	Fault          faults.FaultKind
	ExpectedOrigin trace.Origin
}

// Scenario is a schedulable fault scenario.
type Scenario struct {
	InitialState interface{}
	Execute      func([]Step) (Trace, error)
	FaultOptions map[string][]faults.FaultKind
	Steps        []Step
	MaxSchedules int
	MaxFaults    int
	Seed         int64
	Invariants   []string
}

// ExecutedStep is a step that has been executed with its observation.
type ExecutedStep struct {
	Step        Step
	Observation trace.Event
	Error       error
}

// Trace is the result of a schedule execution.
type Trace struct {
	Steps              []ExecutedStep
	StateDigest        string
	FailureFingerprint string
}

// RunResult is the outcome of exploring a scenario.
type RunResult struct {
	Schedule   []Step
	Trace      Trace
	Violations []trace.Event // events at which violations occurred
	Seed       int64
}

// FrontierNode is a node in the exploration frontier.
type FrontierNode struct {
	State  interface{}
	Trace  Trace
	Steps  []Step
	Digest string
}

// Scheduler implements bounded exhaustive + seeded random exploration (B6).
type Scheduler struct {
	maxSchedules int
	maxFaults    int
	seed         int64
	explored     int
	pruned       int
	timeoutCount int
}

// NewScheduler creates a scheduler with the given bounds.
func NewScheduler(maxSchedules int, maxFaults int, seed int64) *Scheduler {
	return &Scheduler{
		maxSchedules: maxSchedules,
		maxFaults:    maxFaults,
		seed:         seed,
	}
}

// Explore runs bounded exploration over a scenario (B6 algorithm).
func (s *Scheduler) Explore(scenario Scenario) ([]RunResult, error) {
	return s.ExploreContext(context.Background(), scenario)
}

func (s *Scheduler) ExploreContext(ctx context.Context, scenario Scenario) ([]RunResult, error) {
	s.explored, s.pruned, s.timeoutCount = 0, 0, 0
	if scenario.Execute == nil || len(scenario.Steps) == 0 || s.maxSchedules < 1 || s.maxFaults < 0 {
		return nil, fmt.Errorf("scenario executor, steps and valid bounds are required")
	}
	ids := make(map[string]bool)
	for _, step := range scenario.Steps {
		if step.ID == "" || ids[step.ID] {
			return nil, fmt.Errorf("empty or duplicate step ID")
		}
		ids[step.ID] = true
	}
	for _, step := range scenario.Steps {
		for _, dep := range step.DependencyIDs {
			if !ids[dep] {
				return nil, fmt.Errorf("unknown dependency %q", dep)
			}
		}
	}
	rng := rand.New(rand.NewSource(s.seed))
	var results []RunResult
	var visit func([]Step, int) error
	visit = func(prefix []Step, remaining int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(results) >= s.maxSchedules {
			return nil
		}
		if len(prefix) == len(scenario.Steps) {
			schedule := append([]Step(nil), prefix...)
			observed, err := scenario.Execute(schedule)
			if err != nil {
				return err
			}
			results = append(results, RunResult{Schedule: schedule, Trace: observed, Seed: s.seed})
			s.explored++
			return nil
		}
		enabled := canonicalOrder(stepsWithSatisfiedDependencies(prefix, scenario.Steps))
		if len(enabled) == 0 {
			return fmt.Errorf("scenario contains a dependency cycle")
		}
		rng.Shuffle(len(enabled), func(i, j int) { enabled[i], enabled[j] = enabled[j], enabled[i] })
		for _, candidate := range enabled {
			options := append([]faults.FaultKind{faults.NoFault}, scenario.FaultOptions[candidate.ID]...)
			for _, fault := range options {
				next := remaining
				if fault != faults.NoFault {
					if next == 0 {
						s.pruned++
						continue
					}
					next--
				}
				candidate.Fault = fault
				if err := visit(append(prefix, candidate), next); err != nil {
					return err
				}
				if len(results) >= s.maxSchedules {
					return nil
				}
			}
		}
		return nil
	}
	err := visit(nil, s.maxFaults)
	return results, err
}

// Stats returns exploration statistics.
func (s *Scheduler) Stats() (explored, pruned, timeouts int) {
	return s.explored, s.pruned, s.timeoutCount
}

func stepsWithSatisfiedDependencies(taken []Step, all []Step) []Step {
	var enabled []Step
	takenSet := make(map[string]bool)
	for _, t := range taken {
		takenSet[t.ID] = true
	}
	for _, step := range all {
		if takenSet[step.ID] {
			continue
		}
		ok := true
		for _, dep := range step.DependencyIDs {
			if !takenSet[dep] {
				ok = false
				break
			}
		}
		if ok {
			enabled = append(enabled, step)
		}
	}
	return enabled
}

func canonicalOrder(steps []Step) []Step {
	sort.Slice(steps, func(i, j int) bool {
		return steps[i].ID < steps[j].ID
	})
	return steps
}

func allowedFaults(step Step, faultBudget int) []faults.FaultKind {
	var result []faults.FaultKind
	if faultBudget <= 0 {
		result = append(result, faults.NoFault)
		return result
	}
	// Default: no fault + each applicable fault type
	result = append(result, faults.NoFault)
	switch step.Kind {
	case StepKindDeliver:
		result = append(result, faults.DUPLICATE, faults.DELAY, faults.DROP_AND_REDELIVER, faults.CONCURRENT_DELIVERY, faults.INVALID_SIGNATURE)
	case StepKindCrash:
		result = append(result, faults.CRASH_AFTER_DB_COMMIT_BEFORE_ACK)
	case StepKindTimeout:
		result = append(result, faults.TIMEOUT_BEFORE_RESPONSE)
	}
	return result
}

// String returns a human-readable summary.
func (s *Scheduler) String() string {
	return fmt.Sprintf("Scheduler(maxSchedules=%d, maxFaults=%d, seed=%d)", s.maxSchedules, s.maxFaults, s.seed)
}
