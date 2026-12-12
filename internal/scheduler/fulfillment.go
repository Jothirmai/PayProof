package scheduler

import (
	"encoding/json"
	"fmt"
	"runtime"

	"intentguard.ai/internal/faults"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/shrink"
	"intentguard.ai/internal/trace"
)

const FulfillmentModelVersion = "fulfillment-model/v1"

type FulfillmentModel struct {
	LoseReceipt         bool
	UnsafeReadThenWrite bool `json:",omitempty"`
}

type FulfillmentState struct {
	Payment        string
	Receipts       int
	RefundObserved bool
}

type FulfillmentTransition struct {
	Step   Step
	Before FulfillmentState
	After  FulfillmentState
}

type Counterexample struct {
	Version       string
	Seed          int64
	Model         FulfillmentModel
	OriginalSteps int
	Steps         []Step
	Transitions   []FulfillmentTransition
	Violation     invariants.Violation
	Fingerprint   string `json:",omitempty"`
	Toolchain     string `json:",omitempty"`
	Origin        string `json:",omitempty"`
}

func (m FulfillmentModel) Scenario() Scenario {
	return Scenario{
		Steps: []Step{
			{ID: "success", Kind: StepKindDeliver, InputRef: "succeeded"},
			{ID: "stale-failure", Kind: StepKindDeliver, InputRef: "payment_failed"},
			{ID: "refund", Kind: StepKindDeliver, InputRef: "refund"},
			{ID: "quiesce", Kind: StepKindQuiesce, DependencyIDs: []string{"success", "stale-failure", "refund"}},
		},
		FaultOptions: map[string][]faults.FaultKind{"success": {faults.DUPLICATE, faults.CRASH_AFTER_DB_COMMIT_BEFORE_ACK}},
		Execute:      m.trace,
	}
}

func (m FulfillmentModel) ConcurrentScenario() Scenario {
	return Scenario{Execute: m.trace, Steps: []Step{
		{ID: "read-a", Kind: StepKindDeliver, Actor: "worker-a", InputRef: "read-receipt"},
		{ID: "read-b", Kind: StepKindDeliver, Actor: "worker-b", InputRef: "read-receipt"},
		{ID: "write-a", Kind: StepKindDeliver, Actor: "worker-a", InputRef: "write-receipt", DependencyIDs: []string{"read-a"}},
		{ID: "write-b", Kind: StepKindDeliver, Actor: "worker-b", InputRef: "write-receipt", DependencyIDs: []string{"read-b"}},
		{ID: "quiesce", Kind: StepKindQuiesce, DependencyIDs: []string{"write-a", "write-b"}},
	}}
}

func (m FulfillmentModel) trace(steps []Step) (Trace, error) {
	transitions, violation, err := m.Replay(steps)
	if err != nil {
		return Trace{}, err
	}
	var observed Trace
	if violation != nil {
		observed.FailureFingerprint = FulfillmentFingerprint(*violation)
	}
	for _, transition := range transitions {
		observed.Steps = append(observed.Steps, ExecutedStep{Step: transition.Step})
	}
	state, err := json.Marshal(transitions[len(transitions)-1].After)
	observed.StateDigest = string(state)
	return observed, err
}

func FulfillmentFingerprint(violation invariants.Violation) string {
	return violation.InvariantID + ":" + violation.Explanation
}

// Replay executes the closed, in-process model with no external side effects.
func (m FulfillmentModel) Replay(steps []Step) ([]FulfillmentTransition, *invariants.Violation, error) {
	state := FulfillmentState{Payment: "pending"}
	readAbsent := make(map[string]bool)
	var transitions []FulfillmentTransition
	var violation *invariants.Violation
	for i, step := range steps {
		before := state
		switch step.InputRef {
		case "read-receipt":
			if step.Actor == "" {
				return nil, nil, fmt.Errorf("receipt read requires an actor")
			}
			state.Payment = "succeeded"
			readAbsent[step.Actor] = state.Receipts == 0
		case "write-receipt":
			absent, read := readAbsent[step.Actor]
			if !read {
				return nil, nil, fmt.Errorf("receipt write requires its actor's prior read")
			}
			if m.UnsafeReadThenWrite && absent {
				state.Receipts++
			} else if state.Receipts == 0 {
				state.Receipts = 1
			}
		case "succeeded":
			state.Payment = "succeeded"
			if !m.LoseReceipt || step.Fault != faults.CRASH_AFTER_DB_COMMIT_BEFORE_ACK {
				state.Receipts = 1
			}
		case "refund":
			state.RefundObserved = true
		case "payment_failed":
			if state.Payment != "succeeded" {
				state.Payment = "requires_payment_method"
			}
		case "":
			if step.Kind != StepKindQuiesce {
				return nil, nil, fmt.Errorf("unknown model step %s", step.ID)
			}
			if state.Payment == "succeeded" && state.Receipts != 1 {
				explanation := "successful payment has no receipt at quiescence"
				if state.Receipts > 1 {
					explanation = "successful payment has duplicate receipts at quiescence"
				}
				violation = &invariants.Violation{InvariantID: "LCY-03",
					InvariantName: "Exactly-once effect", EventRefs: []int64{int64(i + 1)},
					Explanation: explanation, Severity: "error"}
			}
		default:
			return nil, nil, fmt.Errorf("unknown model input %q", step.InputRef)
		}
		transitions = append(transitions, FulfillmentTransition{Step: step, Before: before, After: state})
	}
	return transitions, violation, nil
}

func (m FulfillmentModel) Minimize(run RunResult) (Counterexample, error) {
	var events []trace.Event
	for i := range run.Schedule {
		events = append(events, trace.Event{Seq: int64(i + 1)})
	}
	selectSteps := func(events []trace.Event) []Step {
		out := make([]Step, 0, len(events))
		for _, event := range events {
			step := run.Schedule[event.Seq-1]
			out = append(out, step)
		}
		return out
	}
	fingerprint := run.Trace.FailureFingerprint
	minimized, err := shrink.NewShrinker().Minimize(events, func(candidate []trace.Event) bool {
		_, violation, err := m.Replay(selectSteps(candidate))
		return err == nil && violation != nil && FulfillmentFingerprint(*violation) == fingerprint
	}, fingerprint)
	if err != nil {
		return Counterexample{}, err
	}
	steps := selectSteps(minimized)
	// The concrete schedule is self-contained after removing irrelevant inputs.
	present := make(map[string]bool)
	for _, step := range steps {
		present[step.ID] = true
	}
	for i, step := range steps {
		steps[i].DependencyIDs = nil
		for _, dep := range step.DependencyIDs {
			if present[dep] {
				steps[i].DependencyIDs = append(steps[i].DependencyIDs, dep)
			}
		}
	}
	transitions, violation, err := m.Replay(steps)
	if err != nil {
		return Counterexample{}, err
	}
	return Counterexample{Version: FulfillmentModelVersion, Seed: run.Seed, Model: m,
		OriginalSteps: len(run.Schedule), Steps: steps, Transitions: transitions, Violation: *violation, Fingerprint: fingerprint,
		Toolchain: runtime.Version(), Origin: "local_simulation"}, nil
}
