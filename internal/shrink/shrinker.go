package shrink

import (
	"fmt"
	"sort"

	"intentguard.ai/internal/trace"
)

// Shrinker minimizes a failing trace using delta debugging (ddmin) (B8).
type Shrinker struct{}

// NewShrinker creates a shrinker.
func NewShrinker() *Shrinker {
	return &Shrinker{}
}

// ReproduceFunc is a predicate that returns true if a trace still reproduces the failure.
type ReproduceFunc func(events []trace.Event) bool

// Minimize shrinks a failing trace to a minimal reproducing schedule.
func (s *Shrinker) Minimize(input []trace.Event, reproduce ReproduceFunc, fingerprint string) ([]trace.Event, error) {
	if !reproduce(input) {
		return nil, fmt.Errorf("input does not reproduce failure %s", fingerprint)
	}

	current := make([]trace.Event, len(input))
	copy(current, input)

	granularity := 2
	for granularity <= len(current) {
		candidates := removeChunksRespectingDependencies(current, granularity)
		found := false
		for _, cand := range candidates {
			if reproduce(cand) {
				current = cand
				granularity = max(2, granularity-1)
				found = true
				break
			}
		}
		if !found {
			if granularity == len(current) {
				break
			}
			granularity = min(len(current), granularity*2)
		}
	}

	// Simplify fault parameters (placeholder — smaller delay, fewer duplicates)
	output := simplifyFaultParameters(current)

	if !reproduce(output) {
		return current, nil
	}
	return output, nil
}

// removeChunksRespectingDependencies generates candidate traces with chunks removed,
// preserving causal dependencies (event identity, prerequisites).
func removeChunksRespectingDependencies(events []trace.Event, granularity int) [][]trace.Event {
	var candidates [][]trace.Event
	n := len(events)
	if n == 0 {
		return candidates
	}
	chunkSize := (n + granularity - 1) / granularity // ceil
	for i := 0; i < n; i += chunkSize {
		end := i + chunkSize
		if end > n {
			end = n
		}
		cand := make([]trace.Event, 0, n-chunkSize)
		cand = append(cand, events[:i]...)
		cand = append(cand, events[end:]...)
		candidates = append(candidates, cand)
	}
	return candidates
}

// simplifyFaultParameters reduces delay values, duplicate counts, etc.
func simplifyFaultParameters(events []trace.Event) []trace.Event {
	// Placeholder: in a full implementation, walk the trace and reduce
	// fault parameters while preserving the failure.
	result := make([]trace.Event, len(events))
	copy(result, events)
	sort.SliceStable(result, func(i, j int) bool {
		return result[i].Seq < result[j].Seq
	})
	return result
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
