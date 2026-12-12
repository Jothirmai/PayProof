package main

import (
	"encoding/json"

	"github.com/spf13/cobra"
	"intentguard.ai/internal/scheduler"
)

func newEvaluateCmd() *cobra.Command {
	var seed int64
	var trials int
	cmd := &cobra.Command{Use: "evaluate", Short: "Compare replay strategies on PayProof's local model corpus", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := scheduler.EvaluateFixtures(cmd.Context(), seed, trials)
			if err != nil {
				return err
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			return encoder.Encode(result)
		}}
	cmd.Flags().Int64Var(&seed, "seed", 42, "Local schedule selection seed")
	cmd.Flags().IntVar(&trials, "control-trials", 1000, "Randomly sampled clean-control runs per model")
	return cmd
}
