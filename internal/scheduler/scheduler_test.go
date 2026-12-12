package scheduler

import (
	"testing"

	"intentguard.ai/internal/faults"
)

func TestSchedulerCreation(t *testing.T) {
	s := NewScheduler(500, 3, 42)
	if s.maxSchedules != 500 {
		t.Errorf("expected maxSchedules 500, got %d", s.maxSchedules)
	}
	if s.maxFaults != 3 {
		t.Errorf("expected maxFaults 3, got %d", s.maxFaults)
	}
	if s.seed != 42 {
		t.Errorf("expected seed 42, got %d", s.seed)
	}
}

func TestSchedulerStats(t *testing.T) {
	s := NewScheduler(100, 2, 7)
	explored, pruned, timeouts := s.Stats()
	if explored != 0 || pruned != 0 || timeouts != 0 {
		t.Errorf("expected zero stats, got %d %d %d", explored, pruned, timeouts)
	}
}

func TestStepsWithSatisfiedDependencies(t *testing.T) {
	all := []Step{
		{ID: "a"},
		{ID: "b", DependencyIDs: []string{"a"}},
		{ID: "c", DependencyIDs: []string{"a", "b"}},
	}
	taken := []Step{{ID: "a"}}
	enabled := stepsWithSatisfiedDependencies(taken, all)
	if len(enabled) != 1 || enabled[0].ID != "b" {
		t.Errorf("expected only 'b' enabled, got %d steps", len(enabled))
	}
}

func TestCanonicalOrder(t *testing.T) {
	steps := []Step{{ID: "c"}, {ID: "a"}, {ID: "b"}}
	ordered := canonicalOrder(steps)
	if ordered[0].ID != "a" || ordered[1].ID != "b" || ordered[2].ID != "c" {
		t.Errorf("expected canonical order a,b,c")
	}
}

func TestAllowedFaults(t *testing.T) {
	step := Step{Kind: StepKindDeliver}
	opts := allowedFaults(step, 3)
	if len(opts) == 0 {
		t.Error("expected at least one fault option")
	}
	hasNoFault := false
	for _, f := range opts {
		if f == faults.NoFault {
			hasNoFault = true
		}
	}
	if !hasNoFault {
		t.Error("expected NoFault in allowed faults")
	}
}
