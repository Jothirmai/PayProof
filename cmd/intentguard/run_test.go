package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"intentguard.ai/internal/report"
	"intentguard.ai/internal/trace"
)

func TestRecordedTraceReport(t *testing.T) {
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "events.jsonl")
	reportPath := filepath.Join(dir, "run.json")
	var input bytes.Buffer
	recorder := trace.NewRecorder("test-run", true)
	for _, payment := range []string{"test_payment_a", "test_payment_b"} {
		for _, kind := range []string{trace.EventPaymentConfirm, trace.EventFulfillmentEffect} {
			event, err := recorder.Record(trace.Event{
				IntentID: "purchase_001", EventType: kind, ProviderObjectRef: payment,
				Origin: trace.OriginLocalSimulation, Status: "succeeded", AmountMinor: 2500, Currency: "usd",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(&input).Encode(event); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(tracePath, input.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	root := newRootCmd()
	root.SetArgs([]string{"run", "--intent", "../../specs/purchase_001.yaml", "--trace", tracePath, "--out", reportPath})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	var result report.RunResult
	if err := readJSON(reportPath, &result); err != nil {
		t.Fatal(err)
	}
	if result.Summary.Clean != 4 || result.Summary.Unsupported != 26 || result.Summary.Violations != 0 {
		t.Fatalf("unexpected summary: %+v", result.Summary)
	}
	root = newRootCmd()
	root.SetArgs([]string{"report", "--input", reportPath, "--format", "html", "--out", filepath.Join(dir, "run.html")})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
}
