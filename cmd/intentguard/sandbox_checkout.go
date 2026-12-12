package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

func newSandboxCheckoutCmd() *cobra.Command {
	var key, purchaseID, stripeEvent string
	var amount int64
	var currency string
	var resumeOriginal, reconcileOnly bool
	cmd := &cobra.Command{
		Use:   "sandbox-checkout",
		Short: "Create or recover an unconfirmed Stripe sandbox payment",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if resumeOriginal && reconcileOnly {
				return fmt.Errorf("choose one checkout recovery mode")
			}
			if cmd.Flags().Changed("stripe-event") && (!reconcileOnly || purchaseID == "" || stripeEvent == "") {
				return fmt.Errorf("--stripe-event requires an event ID, --purchase, and --reconcile-only")
			}
			if os.Getenv("INTENTGUARD_DB_DSN") == "" {
				return fmt.Errorf("explicit INTENTGUARD_DB_DSN required")
			}
			api, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
			if err != nil {
				return err
			}
			if err := configureProcessSandbox(api); err != nil {
				return err
			}
			cfg, err := config.FromEnv()
			if err != nil {
				return fmt.Errorf("invalid database configuration")
			}
			cfg.LogLevel = "silent"
			database, err := db.New(cfg)
			if err != nil {
				return fmt.Errorf("could not connect to checkout database")
			}
			defer database.Close()
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			if purchaseID != "" {
				if cmd.Flags().Changed("request-key") || cmd.Flags().Changed("amount") || cmd.Flags().Changed("currency") {
					return fmt.Errorf("approved checkout derives request parameters from the stored quote")
				}
				checkout := stripe.SandboxCheckout{SandboxProvider: api}
				var payment provider.PaymentSnapshot
				if resumeOriginal {
					payment, err = database.ReplayApprovedCheckout(ctx, checkout, purchaseID)
				} else if stripeEvent != "" {
					payment, err = database.ReconcileApprovedCheckoutFromEvent(ctx, checkout, purchaseID, stripeEvent)
				} else {
					payment, err = requestOperatorCheckout(ctx, database, checkout, purchaseID, reconcileOnly)
				}
				if err != nil {
					if reconcileOnly && errors.Is(err, db.ErrPaymentOutcomeUnknown) {
						return fmt.Errorf("%w. Retain the original request and escalate for provider readback. A verified creation event can be supplied with --stripe-event", err)
					}
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(payment)
			}
			if resumeOriginal || reconcileOnly || !legacySandboxCheckoutEnabled() {
				return fmt.Errorf("an approved purchase is required")
			}
			if key == "" || amount <= 0 {
				return fmt.Errorf("an approved purchase or fixture request key and amount are required")
			}
			payment, err := database.RequestPayment(ctx, stripe.SandboxCheckout{SandboxProvider: api}, provider.CreatePaymentRequest{
				IdempotencyKey: key, AmountMinor: amount, Currency: currency,
			})
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(payment)
		},
	}
	cmd.Flags().StringVar(&key, "request-key", "", "Stable checkout request key")
	cmd.Flags().Int64Var(&amount, "amount", 0, "Amount in minor units")
	cmd.Flags().StringVar(&currency, "currency", "usd", "Currency")
	cmd.Flags().StringVar(&purchaseID, "purchase", "", "Approved purchase ID")
	cmd.Flags().BoolVar(&resumeOriginal, "resume-original", false, "Authorize one same-key create replay for a previously gated checkout")
	cmd.Flags().BoolVar(&reconcileOnly, "reconcile-only", false, "Recover a previously attempted checkout using only Stripe GET requests")
	cmd.Flags().StringVar(&stripeEvent, "stripe-event", "", "Use a retained, signed payment_intent.created event when Stripe listing is inconclusive")
	return cmd
}
