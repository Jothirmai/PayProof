package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider/stripe"
)

func newSandboxDispatchCmd() *cobra.Command {
	group := &cobra.Command{Use: "sandbox-payment", Short: "Confirm or capture an approved sandbox checkout"}
	for _, operation := range []string{"confirm", "capture"} {
		var purchase string
		var amount int64
		action := &cobra.Command{Use: operation, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
			sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
			if err != nil {
				return err
			}
			if err := configureProcessSandbox(sandbox); err != nil {
				return err
			}
			database, err := operatorDB()
			if err != nil {
				return err
			}
			defer database.Close()
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			result, err := dispatchOperatorPayment(ctx, database, stripe.SandboxCheckout{SandboxProvider: sandbox}, purchase, operation, amount)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}}
		action.Flags().StringVar(&purchase, "purchase", "", "Approved purchase UUID")
		_ = action.MarkFlagRequired("purchase")
		if operation == "capture" {
			action.Flags().Int64Var(&amount, "amount", 0, "Final capture amount in minor units")
			_ = action.MarkFlagRequired("amount")
		}
		group.AddCommand(action)
	}
	var reconcilePurchase string
	reconciliation := &cobra.Command{Use: "reconcile", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			return err
		}
		if err := configureProcessSandbox(sandbox); err != nil {
			return err
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		result, err := database.ReconcileCapturedPurchase(ctx, stripe.SandboxCheckout{SandboxProvider: sandbox}, reconcilePurchase)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	reconciliation.Flags().StringVar(&reconcilePurchase, "purchase", "", "Approved purchase UUID")
	_ = reconciliation.MarkFlagRequired("purchase")
	group.AddCommand(reconciliation)
	var auditPurchase string
	audit := &cobra.Command{Use: "audit-expiry", Args: cobra.NoArgs, Short: "Check BND-06 against the durable dispatch journal", RunE: func(cmd *cobra.Command, _ []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		events, err := database.DispatchExpiryTrace(cmd.Context(), auditPurchase)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"purchase_id": auditPurchase, "trace_events": events,
			"findings":                   invariants.NewBND06().Check(events, invariants.CheckContext{}),
			"explicit_approval_findings": invariants.NewBND09().Check(events, invariants.CheckContext{}),
			"provenance_findings":        invariants.NewBND10().Check(events, invariants.CheckContext{}),
			"revocation_findings":        invariants.NewBND11().Check(events, invariants.CheckContext{}),
			"replay_findings":            invariants.NewBND12().Check(events, invariants.CheckContext{}),
			"dispatch_retry_findings":    invariants.NewLCY07().Check(events, invariants.CheckContext{}),
			"capture_limit_findings":     invariants.NewLCY15().Check(events, invariants.CheckContext{})})
	}}
	audit.Flags().StringVar(&auditPurchase, "purchase", "", "Approved purchase UUID")
	_ = audit.MarkFlagRequired("purchase")
	group.AddCommand(audit)
	var recoveryPurchase, recoveryEvent, recoveryPayment string
	recovery := &cobra.Command{Use: "recover-capture", Args: cobra.NoArgs, Short: "Settle a quarantined sandbox capture from read-only Stripe evidence", RunE: func(cmd *cobra.Command, args []string) error {
		sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			return err
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		applied, err := database.RecoverStripeCapture(ctx, stripe.SandboxCheckout{SandboxProvider: sandbox}, recoveryPurchase, recoveryEvent, recoveryPayment)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"purchase_id": recoveryPurchase, "applied": applied})
	}}
	recovery.Flags().StringVar(&recoveryPurchase, "purchase", "", "Approved purchase UUID")
	recovery.Flags().StringVar(&recoveryEvent, "event", "", "Quarantined Stripe event ID")
	recovery.Flags().StringVar(&recoveryPayment, "payment", "", "Existing Stripe PaymentIntent ID")
	for _, flag := range []string{"purchase", "event", "payment"} {
		_ = recovery.MarkFlagRequired(flag)
	}
	group.AddCommand(recovery)
	var expiredPurchase string
	expiry := &cobra.Command{Use: "release-expired-inventory", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			return err
		}
		if err := configureProcessSandbox(sandbox); err != nil {
			return err
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		return database.ReleaseExpiredApprovedInventory(ctx, stripe.SandboxCheckout{SandboxProvider: sandbox}, expiredPurchase)
	}}
	expiry.Flags().StringVar(&expiredPurchase, "purchase", "", "Approved purchase UUID")
	_ = expiry.MarkFlagRequired("purchase")
	group.AddCommand(expiry)
	var disputeID string
	dispute := &cobra.Command{Use: "reconcile-dispute", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			return err
		}
		if err := configureProcessSandbox(sandbox); err != nil {
			return err
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		result, err := database.ReconcileDispute(ctx, stripe.SandboxCheckout{SandboxProvider: sandbox}, disputeID)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	dispute.Flags().StringVar(&disputeID, "dispute", "", "Stripe sandbox dispute ID")
	_ = dispute.MarkFlagRequired("dispute")
	group.AddCommand(dispute)
	var appealPurchase, appealDispute, appealStage string
	var approvedTestEvidence bool
	appeal := &cobra.Command{Use: "submit-appeal-test-evidence", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if !approvedTestEvidence {
			return fmt.Errorf("explicit sandbox evidence submission authorization required")
		}
		sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			return err
		}
		if err := configureProcessSandbox(sandbox); err != nil {
			return err
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		defer cancel()
		status, err := database.SubmitSandboxAppeal(ctx, stripe.SandboxCheckout{SandboxProvider: sandbox}, appealPurchase, appealDispute, appealStage)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"purchase": appealPurchase, "dispute": appealDispute, "stage": appealStage, "status": status})
	}}
	appeal.Flags().StringVar(&appealPurchase, "purchase", "", "Isolated sandbox purchase UUID")
	appeal.Flags().StringVar(&appealDispute, "dispute", "", "Independently verified test dispute ID")
	appeal.Flags().StringVar(&appealStage, "stage", "", "initial or final")
	appeal.Flags().BoolVar(&approvedTestEvidence, "approved-test-evidence", false, "Submit only under explicit authorization for this test stage")
	for _, flag := range []string{"purchase", "dispute", "stage"} {
		_ = appeal.MarkFlagRequired(flag)
	}
	group.AddCommand(appeal)
	return group
}
