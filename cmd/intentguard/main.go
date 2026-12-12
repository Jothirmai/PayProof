package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var (
	version = "v2.0.0-dev"
	commit  = "dev"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "intentguard",
		Short: "PayProof verifies agentic checkout integrations",
		Long: `PayProof tests agentic-checkout integrations against Stripe test mode.
It verifies payment lifecycle correctness, agent authorization binding, and
payment/delivery reconciliation.

Primary integration target: Stripe test mode. No live-mode credentials are accepted.`,
		Version:      version + " (" + commit + ")",
		SilenceUsage: true,
	}

	rootCmd.AddCommand(
		newValidateCmd(),
		newRunCmd(),
		newExploreCmd(),
		newEvaluateCmd(),
		newReplayCmd(),
		newRegressCmd(),
		newReconcileCmd(),
		newSandboxCheckoutCmd(),
		newSandboxDispatchCmd(),
		newMerchantOperatorCmd(),
		newJobStatusCmd(),
		newReportCmd(),
		newServeCmd(),
		newAgentTrustCmd(),
	)

	return rootCmd
}
