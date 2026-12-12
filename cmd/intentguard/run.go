package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"intentguard.ai/internal/intent"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/report"
	"intentguard.ai/internal/trace"
)

func newRunCmd() *cobra.Command {
	var intentPath, tracePath, out string
	cmd := &cobra.Command{
		Use:   "run --intent <intent.yaml> --trace <events.jsonl>",
		Short: "Verify a recorded checkout trace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			spec, err := os.ReadFile(intentPath)
			if err != nil {
				return err
			}
			approved, err := intent.ParseIntent(spec)
			if err != nil {
				return err
			}
			file, err := os.Open(tracePath)
			if err != nil {
				return err
			}
			defer file.Close()
			events, err := readTrace(file, approved.ID)
			if err != nil {
				return err
			}
			result := checkTrace(approved, events)
			if out != "" {
				if err := report.NewGenerator().Write(result, report.FormatJSON, out); err != nil {
					return err
				}
			} else if err := json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
				return err
			}
			if result.Summary.Violations > 0 {
				return fmt.Errorf("recorded trace has %d invariant violations", result.Summary.Violations)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&intentPath, "intent", "", "Canonical intent YAML")
	cmd.Flags().StringVar(&tracePath, "trace", "", "Hash-chained JSONL trace")
	cmd.Flags().StringVar(&out, "out", "", "Output JSON report path (default stdout)")
	_ = cmd.MarkFlagRequired("intent")
	_ = cmd.MarkFlagRequired("trace")
	return cmd
}

func readTrace(reader io.Reader, intentID string) ([]trace.Event, error) {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	var events []trace.Event
	for {
		var event trace.Event
		switch err := decoder.Decode(&event); err {
		case io.EOF:
			if len(events) == 0 {
				return nil, fmt.Errorf("trace is empty")
			}
			return events, trace.VerifyChain(events)
		case nil:
		default:
			return nil, fmt.Errorf("decode trace event %d: %w", len(events)+1, err)
		}
		if event.HashVersion != 2 {
			return nil, fmt.Errorf("trace verification requires version 2 event hashes")
		}
		if event.RunID == "" || (len(events) > 0 && event.RunID != events[0].RunID) {
			return nil, fmt.Errorf("trace must contain exactly one run ID")
		}
		if event.IntentID != "" && event.IntentID != intentID {
			return nil, fmt.Errorf("trace intent ID differs from approved intent")
		}
		events = append(events, event)
	}
}

func checkTrace(approved *intent.Intent, events []trace.Event) report.RunResult {
	catalog := invariants.NewCatalog()
	result := report.RunResult{
		RunID: events[0].RunID, Scenario: approved.ID, GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Summary:    report.Summary{TotalInvariants: len(catalog.IDs())},
		Violations: []invariants.Violation{},
	}
	ctx := invariants.CheckContext{Intent: approved}
	applicable := make(map[string]bool)
	for _, event := range events {
		switch event.EventType {
		case trace.EventPaymentConfirm:
			applicable["BND-01"] = applicable["BND-01"] || event.MerchantID != ""
			applicable["BND-02"] = applicable["BND-02"] || event.AmountMinor > 0
			applicable["BND-04"] = applicable["BND-04"] || event.Currency != ""
		case trace.EventPaymentCreate:
			applicable["BND-01"] = applicable["BND-01"] || event.MerchantID != ""
			applicable["BND-04"] = applicable["BND-04"] || event.Currency != ""
		case trace.EventFulfillmentEffect:
			applicable["LCY-04"] = applicable["LCY-04"] || event.ProviderEventID != ""
			applicable["LCY-02"] = applicable["LCY-02"] || event.ProviderObjectRef != ""
			applicable["LCY-03"] = applicable["LCY-03"] || event.ProviderObjectRef != ""
		}
	}
	for _, id := range catalog.IDs() {
		if !applicable[id] {
			result.Summary.Unsupported++
			result.Unsupported = append(result.Unsupported, id)
			continue
		}
		monitor, _ := catalog.Get(id)
		findings := monitor.Check(events, ctx)
		if len(findings) == 0 {
			result.Summary.Clean++
		}
		result.Violations = append(result.Violations, findings...)
	}
	result.Summary.Violations = len(result.Violations)
	if result.Summary.Violations > 0 {
		result.Summary.ExitStatus = 1
	}
	return result
}
