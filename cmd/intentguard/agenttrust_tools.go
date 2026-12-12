package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/telemetry"
)

func newPayProofAgentRunCmd() *cobra.Command {
	var intent, approval, purchase, modelName, fixture string
	var sandboxEnabled bool
	var budget agent.ClaudeBudget
	cmd := &cobra.Command{
		Use: "run", Short: "Run a scoped fixture or explicitly enabled Claude tool loop", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			stopTracing, err := telemetry.Setup("payproof-agenttrust-cli")
			if err != nil {
				return err
			}
			defer stopTracing()
			intentID, err := uuid.Parse(intent)
			if err != nil || intentID == uuid.Nil {
				return errors.New("provide an intent UUID")
			}
			purchaseID, err := uuid.Parse(purchase)
			if err != nil || purchaseID == uuid.Nil {
				return errors.New("provide a stable logical purchase UUID")
			}
			var approvalID uuid.UUID
			if approval != "" {
				approvalID, err = uuid.Parse(approval)
				if err != nil || approvalID == uuid.Nil {
					return errors.New("provide a valid human approval UUID")
				}
			}
			if (modelName == "") == (fixture == "") {
				return errors.New("select exactly one fixture or an explicit Claude model")
			}
			var model agent.ToolModel
			if fixture != "" {
				model, err = agent.NewToolFixture(fixture)
			} else {
				if os.Getenv("PAYPROOF_ENABLE_PAID_CLAUDE") != "1" {
					return errors.New("Claude calls require PAYPROOF_ENABLE_PAID_CLAUDE=1")
				}
				model, err = agent.NewClaude(os.Getenv("ANTHROPIC_API_KEY"), modelName, budget)
			}
			if err != nil {
				return err
			}
			dsn := os.Getenv("INTENTGUARD_AGENTTRUST_DB_DSN")
			if dsn == "" {
				return errors.New("configure INTENTGUARD_AGENTTRUST_DB_DSN")
			}
			database, err := sql.Open("pgx", dsn)
			if err != nil {
				return errors.New("invalid database configuration")
			}
			defer database.Close()
			ctx := cmd.Context()
			principal, err := auth.Authenticate(ctx, database, "Bearer "+os.Getenv("INTENTGUARD_AGENTTRUST_TOKEN"))
			if err != nil || principal.Role != auth.Controller {
				return errors.New("a valid controller credential is required")
			}
			gateway := agent.ToolLoop{DB: database}
			if sandboxEnabled {
				if os.Getenv("INTENTGUARD_DB_DSN") == "" {
					return errors.New("explicit INTENTGUARD_DB_DSN required for sandbox execution")
				}
				owner, err := operatorDB()
				if err != nil {
					return err
				}
				defer owner.Close()
				api, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
				if err != nil {
					return err
				}
				sandbox := stripe.SandboxCheckout{SandboxProvider: api}
				gateway.Checkout = func(ctx context.Context, p auth.Principal, grant uuid.UUID, operation string) (string, error) {
					if operation == "status" {
						checkout, err := owner.PayProofCheckoutState(ctx, p.Scope, p.ID, grant)
						return checkout.State, err
					}
					var snapshot provider.PaymentSnapshot
					var err error
					if operation == "create" {
						snapshot, err = owner.RequestPayProofCheckout(ctx, sandbox, p.Scope, p.ID, grant)
					} else {
						snapshot, err = owner.DispatchPayProofPayment(ctx, sandbox, p.Scope, p.ID, grant, operation)
					}
					return snapshot.Status, err
				}
			}
			run, err := gateway.Run(ctx, principal, intentID, approvalID, purchaseID, model)
			if run.ID != uuid.Nil {
				if outputErr := json.NewEncoder(cmd.OutOrStdout()).Encode(run); outputErr != nil {
					return outputErr
				}
			}
			return err
		},
	}
	cmd.Flags().StringVar(&intent, "intent", "", "Reviewed intent UUID")
	cmd.Flags().StringVar(&approval, "approval", "", "Human approval UUID")
	cmd.Flags().StringVar(&purchase, "purchase", "", "Logical purchase UUID")
	cmd.Flags().StringVar(&modelName, "model", "", "Explicit Claude model for a paid run")
	cmd.Flags().StringVar(&fixture, "fixture", "", "Fixture: approved, price, seller, quantity, currency or prompt")
	cmd.Flags().BoolVar(&sandboxEnabled, "execute-sandbox", false, "Allow grant-bound sandbox payment mutations")
	cmd.Flags().Int64Var(&budget.InputTokens, "max-input-tokens", 12000, "Maximum reserved input tokens per Claude run")
	cmd.Flags().Int64Var(&budget.OutputTokens, "max-output-tokens", 1536, "Maximum reserved output tokens per Claude run")
	cmd.Flags().Int64Var(&budget.CostMicroUSD, "max-cost-microusd", 0, "Explicit estimated spend budget in millionths of USD")
	cmd.Flags().Int64Var(&budget.InputPricePerMillion, "input-price-microusd-per-million", 0, "Configured model input price in millionths of USD per million tokens")
	cmd.Flags().Int64Var(&budget.OutputPricePerMillion, "output-price-microusd-per-million", 0, "Configured model output price in millionths of USD per million tokens")
	return cmd
}
