package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"intentguard.ai/internal/report"
	"intentguard.ai/internal/scheduler"
)

func newExploreCmd() *cobra.Command {
	var scenario, out, reportOut string
	var seed int64
	var maxSchedules int
	var mutation, unsafeRace bool
	cmd := &cobra.Command{
		Use:   "explore --scenario concurrent-fulfillment",
		Short: "Explore the deterministic local fulfillment model",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if scenario != "concurrent-fulfillment" && scenario != "duplicate-fulfillment" {
				return fmt.Errorf("supported scenarios: concurrent-fulfillment and duplicate-fulfillment")
			}
			if (unsafeRace && scenario != "duplicate-fulfillment") || (mutation && scenario != "concurrent-fulfillment") {
				return fmt.Errorf("select the matching scenario for the mutation")
			}
			model := scheduler.FulfillmentModel{LoseReceipt: mutation, UnsafeReadThenWrite: unsafeRace}
			plan := model.Scenario()
			if scenario == "duplicate-fulfillment" {
				plan = model.ConcurrentScenario()
			}
			runs, err := scheduler.NewScheduler(maxSchedules, 1, seed).ExploreContext(cmd.Context(), plan)
			if err != nil {
				return err
			}
			result := report.RunResult{RunID: fmt.Sprintf("%s-%d", scenario, seed), Scenario: scenario, Seed: seed,
				GeneratedAt: time.Now().UTC().Format(time.RFC3339), Summary: report.Summary{TotalInvariants: 1, Clean: 1}}
			for _, run := range runs {
				if run.Trace.FailureFingerprint == "" {
					continue
				}
				artifact, err := model.Minimize(run)
				if err != nil {
					return err
				}
				raw, err := json.MarshalIndent(artifact, "", "  ")
				if err != nil {
					return err
				}
				if err := os.WriteFile(out, append(raw, '\n'), 0600); err != nil {
					return err
				}
				result.Violations = append(result.Violations, artifact.Violation)
				result.Summary = report.Summary{TotalInvariants: 1, Violations: 1, ExitStatus: 1}
				if reportOut != "" {
					if err := report.NewGenerator().Write(result, report.FormatJSON, reportOut); err != nil {
						return err
					}
				}
				return fmt.Errorf("modeled invariant %s failed; counterexample: %s", artifact.Violation.InvariantID, out)
			}
			if reportOut != "" {
				if err := report.NewGenerator().Write(result, report.FormatJSON, reportOut); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%d schedules verified (seed %d)\n", len(runs), seed)
			return err
		},
	}
	cmd.Flags().StringVar(&scenario, "scenario", "concurrent-fulfillment", "Scenario name")
	cmd.Flags().Int64Var(&seed, "seed", 42, "Random seed")
	cmd.Flags().IntVar(&maxSchedules, "max-schedules", 500, "Maximum schedules")
	cmd.Flags().StringVar(&out, "out", "counterexample.json", "Counterexample file")
	cmd.Flags().StringVar(&reportOut, "report-out", "", "Optional JSON verification report")
	cmd.Flags().BoolVar(&mutation, "simulate-lost-receipt", false, "Demonstrate a simulated lost receipt")
	cmd.Flags().BoolVar(&unsafeRace, "simulate-duplicate-receipt", false, "Use a vulnerable read-then-write fulfillment model")
	return cmd
}
