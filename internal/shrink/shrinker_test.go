package shrink

import (
	"testing"

	"intentguard.ai/internal/trace"
)

func TestShrinkerMinimize(t *testing.T) {
	s := NewShrinker()

	events := []trace.Event{
		{Seq: 1, EventType: trace.EventFulfillmentEffect},
		{Seq: 2, EventType: trace.EventFulfillmentEffect},
		{Seq: 3, EventType: trace.EventProviderEvent},
	}

	reproduce := func(e []trace.Event) bool {
		count := 0
		for _, ev := range e {
			if ev.EventType == trace.EventFulfillmentEffect {
				count++
			}
		}
		return count >= 2
	}

	result, err := s.Minimize(events, reproduce, "LCY-03")
	if err != nil {
		t.Fatal(err)
	}

	if len(result) != 2 {
		t.Errorf("expected 2 events after minimize, got %d", len(result))
	}

	// Should still reproduce
	if !reproduce(result) {
		t.Error("minimized trace should still reproduce failure")
	}
}

func TestShrinkerInputNotReproducing(t *testing.T) {
	s := NewShrinker()
	events := []trace.Event{
		{Seq: 1, EventType: trace.EventProviderEvent},
	}
	reproduce := func(e []trace.Event) bool { return false }
	_, err := s.Minimize(events, reproduce, "LCY-03")
	if err == nil {
		t.Error("expected error when input does not reproduce")
	}
}
