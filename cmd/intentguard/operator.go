package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/effecthttp"
	"intentguard.ai/internal/invariants"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/trace"
)

func newMerchantOperatorCmd() *cobra.Command {
	group := &cobra.Command{Use: "operator", Short: "Provision trusted merchants and quotes using a database owner session"}
	var merchant, account, quotePath string
	provision := &cobra.Command{
		Use: "provision-merchant", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			database, err := operatorDB()
			if err != nil {
				return err
			}
			defer database.Close()
			return database.ProvisionMerchant(cmd.Context(), merchant, account)
		},
	}
	provision.Flags().StringVar(&merchant, "merchant", "", "Trusted merchant ID")
	provision.Flags().StringVar(&account, "stripe-account", "", "Verified sandbox account ID")
	_ = provision.MarkFlagRequired("merchant")
	_ = provision.MarkFlagRequired("stripe-account")
	quote := &cobra.Command{
		Use: "approve-quote", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var input db.QuoteApproval
			if err := readJSON(quotePath, &input); err != nil {
				return err
			}
			database, err := operatorDB()
			if err != nil {
				return err
			}
			defer database.Close()
			result, err := approveOperatorQuote(cmd.Context(), database, input)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
				"purchase_id": result.PurchaseID, "approved_at": result.ApprovedAt, "expires_at": result.ExpiresAt,
			})
		},
	}
	quote.Flags().StringVar(&quotePath, "input", "", "Operator-approved quote JSON file")
	_ = quote.MarkFlagRequired("input")
	var grantPath string
	grant := &cobra.Command{Use: "issue-reusable-grant", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		var input db.ReusableGrant
		if err := readJSON(grantPath, &input); err != nil {
			return err
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		return database.IssueReusableGrant(cmd.Context(), input)
	}}
	grant.Flags().StringVar(&grantPath, "input", "", "Operator-approved reusable grant JSON file")
	_ = grant.MarkFlagRequired("input")
	var stockMerchant, item string
	var available int64
	stock := &cobra.Command{Use: "set-initial-inventory", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		return database.SetInitialInventory(cmd.Context(), stockMerchant, item, available)
	}}
	stock.Flags().StringVar(&stockMerchant, "merchant", "", "Merchant ID")
	stock.Flags().StringVar(&item, "item", "", "Item ID")
	stock.Flags().Int64Var(&available, "available", 0, "Initial available quantity")
	_ = stock.MarkFlagRequired("merchant")
	_ = stock.MarkFlagRequired("item")
	_ = stock.MarkFlagRequired("available")
	var provisionalPurchase string
	provisional := &cobra.Command{Use: "grant-reference-provisional", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		sandbox, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			return err
		}
		if err := configureProcessSandbox(sandbox); err != nil {
			return err
		}
		return database.GrantReferenceProvisional(cmd.Context(), stripe.SandboxCheckout{SandboxProvider: sandbox}, provisionalPurchase)
	}}
	provisional.Flags().StringVar(&provisionalPurchase, "purchase", "", "Approved purchase UUID")
	_ = provisional.MarkFlagRequired("purchase")
	var sandboxDebitPurchase string
	sandboxDebit := &cobra.Command{Use: "enable-sandbox-bank-debit", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		return database.EnableSandboxBankDebit(cmd.Context(), sandboxDebitPurchase)
	}}
	sandboxDebit.Flags().StringVar(&sandboxDebitPurchase, "purchase", "", "Approved sandbox failure fixture purchase UUID")
	_ = sandboxDebit.MarkFlagRequired("purchase")
	var cardPurchase, cardFixture string
	sandboxCard := &cobra.Command{Use: "select-sandbox-card-fixture", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if stripe.SandboxCardPaymentMethod(cardFixture) == "" {
			return fmt.Errorf("unsupported sandbox card fixture")
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		return database.SelectSandboxCardFixture(cmd.Context(), cardPurchase, cardFixture)
	}}
	sandboxCard.Flags().StringVar(&cardPurchase, "purchase", "", "Approved sandbox purchase UUID")
	sandboxCard.Flags().StringVar(&cardFixture, "fixture", "", "decline, pending_refund, late_refund, appeal, or available_balance")
	_ = sandboxCard.MarkFlagRequired("purchase")
	_ = sandboxCard.MarkFlagRequired("fixture")
	var externalPurchase string
	external := &cobra.Command{Use: "enable-external-fulfillment", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		return database.EnableExternalFulfillment(cmd.Context(), externalPurchase)
	}}
	external.Flags().StringVar(&externalPurchase, "purchase", "", "Approved purchase UUID")
	_ = external.MarkFlagRequired("purchase")
	var effectKey string
	reconcile := &cobra.Command{Use: "reconcile-external-fulfillment", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		client, err := effecthttp.NewFulfillmentClient(os.Getenv("INTENTGUARD_REFERENCE_FULFILLMENT_URL"), os.Getenv("INTENTGUARD_REFERENCE_FULFILLMENT_TOKEN"))
		if err != nil {
			return err
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		observed, err := database.ReconcileExternalFulfillment(cmd.Context(), client, effectKey)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(observed)
	}}
	reconcile.Flags().StringVar(&effectKey, "effect", "", "Stable external effect key")
	_ = reconcile.MarkFlagRequired("effect")
	var auditIntent string
	audit := &cobra.Command{Use: "audit-single-use", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		events, err := database.SingleUseCaptureTrace(cmd.Context(), auditIntent)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"trace_events": events, "findings": invariants.NewBND07().Check(events, invariants.CheckContext{})})
	}}
	audit.Flags().StringVar(&auditIntent, "intent", "", "Single-use intent UUID")
	_ = audit.MarkFlagRequired("intent")
	var auditCheckoutPurchase, auditCheckoutEvidence string
	checkoutAudit := &cobra.Command{Use: "audit-checkout", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var events []trace.Event
		if auditCheckoutEvidence != "" {
			var evidence struct {
				Events     []trace.Event          `json:"trace_events"`
				Chains     bool                   `json:"chains_verified,omitempty"`
				Retry      []invariants.Violation `json:"retry_findings"`
				Provenance []invariants.Violation `json:"provenance_findings"`
				Timeout    []invariants.Violation `json:"timeout_findings"`
			}
			if err := readJSON(auditCheckoutEvidence, &evidence); err != nil {
				return err
			}
			events = evidence.Events
		} else {
			database, err := operatorDB()
			if err != nil {
				return err
			}
			defer database.Close()
			events, err = database.CheckoutCreationTrace(cmd.Context(), auditCheckoutPurchase)
			if err != nil {
				return err
			}
		}
		if len(events) == 0 {
			return fmt.Errorf("checkout audit has no retained events")
		}
		if err := trace.VerifyChain(events); err != nil {
			return err
		}
		for _, event := range events {
			if event.LogicalPurchaseID != auditCheckoutPurchase || event.EventType != trace.EventCheckoutRecovery {
				return fmt.Errorf("checkout audit purchase or event type mismatch")
			}
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"trace_events": events, "chains_verified": true,
			"retry_findings":      invariants.NewLCY07().Check(events, invariants.CheckContext{}),
			"provenance_findings": invariants.NewBND10().Check(events, invariants.CheckContext{}),
			"timeout_findings":    invariants.NewLCY08().Check(events, invariants.CheckContext{})})
	}}
	checkoutAudit.Flags().StringVar(&auditCheckoutPurchase, "purchase", "", "Approved purchase UUID")
	checkoutAudit.Flags().StringVar(&auditCheckoutEvidence, "evidence", "", "Verify an exported checkout audit offline")
	_ = checkoutAudit.MarkFlagRequired("purchase")
	var ledgerPurchase, ledgerEvidence string
	ledgerAudit := &cobra.Command{Use: "audit-ledger", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var events []trace.Event
		if ledgerEvidence != "" {
			var report struct {
				Events []trace.Event          `json:"trace_events"`
				Chains bool                   `json:"chains_verified,omitempty"`
				Ledger []invariants.Violation `json:"findings"`
				Refund []invariants.Violation `json:"refund_findings"`
			}
			if err := readJSON(ledgerEvidence, &report); err != nil {
				return err
			}
			events = report.Events
		} else {
			database, err := operatorDB()
			if err != nil {
				return err
			}
			defer database.Close()
			events, err = database.LedgerConsistencyTrace(cmd.Context(), ledgerPurchase)
			if err != nil {
				return err
			}
		}
		if len(events) != 1 || events[0].LogicalPurchaseID != ledgerPurchase || events[0].EventType != trace.EventLedgerSnapshot {
			return fmt.Errorf("expected one ledger snapshot for the selected purchase")
		}
		if err := trace.VerifyChain(events); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
			"trace_events": events, "chains_verified": true, "findings": invariants.NewLCY17().Check(events, invariants.CheckContext{}),
			"refund_findings": invariants.NewLCY10().Check(events, invariants.CheckContext{}),
		})
	}}
	ledgerAudit.Flags().StringVar(&ledgerPurchase, "purchase", "", "Purchase UUID")
	ledgerAudit.Flags().StringVar(&ledgerEvidence, "evidence", "", "Verify an exported ledger audit offline")
	_ = ledgerAudit.MarkFlagRequired("purchase")
	var disputePurchase, disputeEvidence string
	disputeAudit := &cobra.Command{Use: "audit-dispute", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var events []trace.Event
		if disputeEvidence != "" {
			var report struct {
				Events   []trace.Event          `json:"trace_events"`
				Chains   bool                   `json:"chains_verified"`
				Findings []invariants.Violation `json:"findings"`
			}
			if err := readJSON(disputeEvidence, &report); err != nil {
				return err
			}
			events = report.Events
		} else {
			database, err := operatorDB()
			if err != nil {
				return err
			}
			defer database.Close()
			events, err = database.DisputeHoldTrace(cmd.Context(), disputePurchase)
			if err != nil {
				return err
			}
		}
		if len(events) == 0 {
			return fmt.Errorf("no local dispute with verified capture for the selected purchase")
		}
		for _, event := range events {
			if event.LogicalPurchaseID != disputePurchase || event.EventType != trace.EventDisputeHoldSnapshot {
				return fmt.Errorf("dispute audit purchase or event type mismatch")
			}
		}
		if err := trace.VerifyChain(events); err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
			"trace_events": events, "chains_verified": true, "findings": invariants.NewLCY16().Check(events, invariants.CheckContext{}),
		})
	}}
	disputeAudit.Flags().StringVar(&disputePurchase, "purchase", "", "Purchase UUID")
	disputeAudit.Flags().StringVar(&disputeEvidence, "evidence", "", "Verify an exported dispute audit offline")
	_ = disputeAudit.MarkFlagRequired("purchase")
	var lifecyclePurchase string
	lifecycleAudit := &cobra.Command{Use: "audit-stripe-lifecycle", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		events, err := database.ManagedStripeLifecycleTrace(cmd.Context(), lifecyclePurchase)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"trace_events": events,
			"transition_findings":   invariants.NewLCY01().Check(events, invariants.CheckContext{}),
			"terminal_findings":     invariants.NewLCY06().Check(events, invariants.CheckContext{}),
			"cancellation_findings": invariants.NewLCY11().Check(events, invariants.CheckContext{})})
	}}
	lifecycleAudit.Flags().StringVar(&lifecyclePurchase, "purchase", "", "Approved purchase UUID")
	_ = lifecycleAudit.MarkFlagRequired("purchase")
	var compensationPurchase string
	compensationAudit := &cobra.Command{Use: "audit-compensation", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		events, err := database.CompensationTrace(cmd.Context(), compensationPurchase)
		if err != nil {
			return err
		}
		grants, err := database.ProvisionalGrantTrace(cmd.Context(), compensationPurchase)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"trace_events": events, "findings": invariants.NewLCY09().Check(events, invariants.CheckContext{}),
			"provisional_trace_events": grants, "provisional_findings": invariants.NewLCY02().Check(grants, invariants.CheckContext{})})
	}}
	compensationAudit.Flags().StringVar(&compensationPurchase, "purchase", "", "Purchase UUID")
	_ = compensationAudit.MarkFlagRequired("purchase")
	var fulfillmentPurchase, fulfillmentEvidence string
	fulfillmentAudit := &cobra.Command{Use: "audit-fulfillment", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var evidence struct {
			Ordinary    []trace.Event          `json:"ordinary_trace"`
			Provisional []trace.Event          `json:"provisional_trace"`
			Findings    []invariants.Violation `json:"findings"`
		}
		if fulfillmentEvidence != "" {
			if err := readJSON(fulfillmentEvidence, &evidence); err != nil {
				return err
			}
			if len(evidence.Ordinary)+len(evidence.Provisional) == 0 {
				return fmt.Errorf("fulfillment audit has no retained effects")
			}
			for _, events := range [][]trace.Event{evidence.Ordinary, evidence.Provisional} {
				if len(events) == 0 {
					continue
				}
				if err := trace.VerifyChain(events); err != nil {
					return err
				}
				for _, event := range events {
					if event.LogicalPurchaseID != fulfillmentPurchase {
						return fmt.Errorf("fulfillment audit purchase mismatch")
					}
				}
			}
			findings := invariants.NewLCY02().Check(append(evidence.Ordinary, evidence.Provisional...), invariants.CheckContext{})
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"chains_verified": true, "findings": findings}); err != nil {
				return err
			}
			if len(findings) > 0 {
				return fmt.Errorf("fulfillment audit has %d findings", len(findings))
			}
			return nil
		}
		database, err := operatorDB()
		if err != nil {
			return err
		}
		defer database.Close()
		ordinary, err := database.OrdinaryFulfillmentTrace(cmd.Context(), fulfillmentPurchase)
		if err != nil {
			return err
		}
		provisional, err := database.ProvisionalGrantTrace(cmd.Context(), fulfillmentPurchase)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"ordinary_trace": ordinary, "provisional_trace": provisional,
			"findings": invariants.NewLCY02().Check(append(ordinary, provisional...), invariants.CheckContext{})})
	}}
	fulfillmentAudit.Flags().StringVar(&fulfillmentPurchase, "purchase", "", "Purchase UUID")
	fulfillmentAudit.Flags().StringVar(&fulfillmentEvidence, "evidence", "", "Verify an exported audit JSON file offline")
	_ = fulfillmentAudit.MarkFlagRequired("purchase")
	group.AddCommand(provision, quote, grant, stock, provisional, sandboxDebit, sandboxCard, external, reconcile, audit, checkoutAudit, ledgerAudit, disputeAudit, lifecycleAudit, compensationAudit, fulfillmentAudit)
	return group
}

func operatorDB() (*db.DB, error) {
	if os.Getenv("INTENTGUARD_DB_DSN") == "" {
		return nil, fmt.Errorf("explicit INTENTGUARD_DB_DSN required")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return nil, fmt.Errorf("invalid database configuration")
	}
	cfg.LogLevel = "silent"
	database, err := db.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("could not connect to operator database")
	}
	return database, nil
}
