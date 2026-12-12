package report

import (
	"os"
	"path/filepath"
	"testing"

	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/trace"
)

func TestGeneratorWriteJSON(t *testing.T) {
	g := NewGenerator()
	result := RunResult{
		RunID:    "run-1",
		Scenario: "duplicate-webhook",
		Seed:     42,
		Summary:  Summary{TotalInvariants: 30, Violations: 1, Clean: 29, Unsupported: 0, ExitStatus: 1},
		Violations: []invariants.Violation{
			{InvariantID: "LCY-03", InvariantName: "Exactly-once effect", Severity: "error", Explanation: "duplicate fulfillment", EventRefs: []int64{1, 2}},
		},
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "report.json")
	if err := g.Write(result, FormatJSON, path); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) == "" {
		t.Error("expected non-empty JSON output")
	}
}

func TestGeneratorWriteHTML(t *testing.T) {
	g := NewGenerator()
	result := RunResult{
		RunID:    "run-1",
		Scenario: "duplicate-webhook",
		Seed:     42,
		Summary:  Summary{TotalInvariants: 30, Violations: 0, Clean: 30, Unsupported: 0, ExitStatus: 0},
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "report.html")
	if err := g.Write(result, FormatHTML, path); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Error("expected non-empty HTML output")
	}
}

func TestGeneratorWriteSARIF(t *testing.T) {
	g := NewGenerator()
	result := RunResult{
		RunID:    "run-1",
		Scenario: "duplicate-webhook",
		Seed:     42,
		Summary:  Summary{TotalInvariants: 30, Violations: 1, Clean: 29, Unsupported: 0, ExitStatus: 1},
		Violations: []invariants.Violation{
			{InvariantID: "LCY-03", InvariantName: "Exactly-once effect", Severity: "error", Explanation: "duplicate fulfillment", EventRefs: []int64{1}},
		},
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "report.sarif")
	if err := g.Write(result, FormatSARIF, path); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Error("expected non-empty SARIF output")
	}
}

func TestTraceEventTypes(t *testing.T) {
	// Ensure trace event type constants exist
	_ = trace.EventApprovalGranted
	_ = trace.EventPaymentConfirm
	_ = trace.EventFulfillmentEffect
}
