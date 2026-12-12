package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"intentguard.ai/internal/intent"
)

func newValidateCmd() *cobra.Command {
	var intentPath string

	cmd := &cobra.Command{
		Use:   "validate <intent.yaml>",
		Short: "Validate a canonical intent spec",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := intentPath
			if path == "" && len(args) == 1 {
				path = args[0]
			}
			if path == "" {
				return fmt.Errorf("intent file required: intentguard intent validate <intent.yaml>")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read intent: %w", err)
			}
			it, err := intent.ParseIntent(data)
			if err != nil {
				return fmt.Errorf("invalid intent: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Intent %s is valid\n", it.ID)
			fmt.Fprintf(cmd.OutOrStdout(), "  Schema: %s\n", it.Schema)
			fmt.Fprintf(cmd.OutOrStdout(), "  Merchant(s): %v\n", it.Merchant.Allowed)
			fmt.Fprintf(cmd.OutOrStdout(), "  Currency: %s\n", it.Purchase.Currency)
			fmt.Fprintf(cmd.OutOrStdout(), "  Max total: %d minor units\n", it.Purchase.Limits.MaxTotal)
			fmt.Fprintf(cmd.OutOrStdout(), "  Cart digest: %s\n", it.CartDigestHex())
			fmt.Fprintf(cmd.OutOrStdout(), "  Approval required: %v (expires in %d seconds, single-use: %v)\n",
				it.Buyer.Approval.Required, it.Buyer.Approval.ExpiresInSeconds, it.Buyer.Approval.SingleUse)
			return nil
		},
	}
	group := &cobra.Command{Use: "intent", Short: "Work with purchase intents", Args: cmd.Args, RunE: cmd.RunE}
	group.PersistentFlags().StringVar(&intentPath, "intent", "", "Path to intent YAML file")
	group.AddCommand(cmd)
	return group
}
