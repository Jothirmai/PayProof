package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/spf13/cobra"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

func newAgentTrustCmd() *cobra.Command {
	root := &cobra.Command{Use: "agenttrust", Short: "Provision local AgentTrust identities"}
	var scope, role string
	provision := &cobra.Command{
		Use:   "provision",
		Short: "Register a developer credential and create its agent for a controller",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			scopeID, err := uuid.Parse(scope)
			if err != nil || scopeID == uuid.Nil || (role != auth.Controller && role != auth.Auditor && role != auth.Approver && role != auth.BillingObserver && role != auth.DeliveryObserver) {
				return errors.New("provide a scope UUID and a supported developer or observer role")
			}
			digest, err := auth.TokenDigest(os.Getenv("INTENTGUARD_AGENTTRUST_TOKEN"))
			if err != nil {
				return errors.New("set INTENTGUARD_AGENTTRUST_TOKEN to 32 random bytes encoded as lowercase hex")
			}
			dsn := os.Getenv("INTENTGUARD_DB_DSN")
			if dsn == "" {
				return errors.New("set INTENTGUARD_DB_DSN explicitly before provisioning")
			}
			database, err := sql.Open("pgx", dsn)
			if err != nil {
				return errors.New("invalid provisioning database configuration")
			}
			defer database.Close()
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
			defer cancel()
			tx, err := database.BeginTx(ctx, nil)
			if err != nil {
				return errors.New("could not connect to provisioning database")
			}
			defer tx.Rollback()

			var principalID uuid.UUID
			// Reusing the same credential for this scope and role returns the original identity.
			err = tx.QueryRowContext(ctx, `
				INSERT INTO at_principals (scope_id, id, role, token_digest) VALUES ($1, $2, $3, $4)
				ON CONFLICT (token_digest) DO NOTHING RETURNING id`,
				scopeID, uuid.New(), role, digest[:]).Scan(&principalID)
			created := err == nil
			if errors.Is(err, sql.ErrNoRows) {
				err = tx.QueryRowContext(ctx, `
					SELECT id FROM at_principals
					WHERE token_digest = $1 AND scope_id = $2 AND role = $3 AND disabled_at IS NULL`,
					digest[:], scopeID, role).Scan(&principalID)
			}
			if err != nil {
				return errors.New("could not register developer credential for this scope and role")
			}
			result := map[string]uuid.UUID{"scope_id": scopeID, "principal_id": principalID}
			if role == auth.Controller {
				var agentID uuid.UUID
				if created {
					agentID = uuid.New()
					_, err = tx.ExecContext(ctx, `INSERT INTO at_agents (scope_id, id, controller_id) VALUES ($1, $2, $3)`,
						scopeID, agentID, principalID)
				} else {
					err = tx.QueryRowContext(ctx, `SELECT id FROM at_agents
						WHERE scope_id = $1 AND controller_id = $2 AND disabled_at IS NULL
						ORDER BY id LIMIT 1`, scopeID, principalID).Scan(&agentID)
				}
				if err != nil {
					return errors.New("could not resolve an active agent for this controller")
				}
				result["agent_id"] = agentID
			}
			if err := tx.Commit(); err != nil {
				return errors.New("could not commit developer provisioning")
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
	provision.Flags().StringVar(&scope, "scope", "", "Scope UUID")
	provision.Flags().StringVar(&role, "role", "", "Role: controller, auditor, approver, billing_observer, or delivery_observer")
	root.AddCommand(provision, newPayProofCheckoutCmd(), newPayProofAgentRunCmd(), newAgentAuditCmd(), newAgentCredentialCmd())
	return root
}

func newPayProofCheckoutCmd() *cobra.Command {
	var grant, operation string
	var create bool
	cmd := &cobra.Command{
		Use:   "checkout",
		Short: "Prepare, create, confirm, capture or inspect a PayProof sandbox checkout",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if create {
				if cmd.Flags().Changed("operation") {
					return errors.New("use either --create or --operation")
				}
				operation = "create"
			}
			switch operation {
			case "prepare", "status", "create", "confirm", "capture":
			default:
				return errors.New("operation must be prepare, status, create, confirm or capture")
			}
			grantID, err := uuid.Parse(grant)
			if err != nil || grantID == uuid.Nil {
				return errors.New("provide a valid PayProof grant UUID")
			}
			if os.Getenv("INTENTGUARD_DB_DSN") == "" {
				return errors.New("explicit INTENTGUARD_DB_DSN required")
			}
			database, err := operatorDB()
			if err != nil {
				return err
			}
			defer database.Close()
			sqlDB, err := database.DB.DB()
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			principal, err := auth.Authenticate(ctx, sqlDB, "Bearer "+os.Getenv("INTENTGUARD_AGENTTRUST_TOKEN"))
			if err != nil || principal.Role != auth.Controller {
				return errors.New("a valid controller credential is required")
			}
			if operation == "status" {
				status, err := database.PayProofCheckoutState(ctx, principal.Scope, principal.ID, grantID)
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
			}
			if operation == "prepare" {
				checkout, err := database.PreparePayProofCheckout(ctx, principal.Scope, principal.ID, grantID)
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(checkout)
			}
			api, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
			if err != nil {
				return err
			}
			if err := configureProcessSandbox(api); err != nil {
				return err
			}
			sandbox := stripe.SandboxCheckout{SandboxProvider: api}
			var payment provider.PaymentSnapshot
			if operation == "create" {
				payment, err = database.RequestPayProofCheckout(ctx, sandbox, principal.Scope, principal.ID, grantID)
			} else {
				payment, err = database.DispatchPayProofPayment(ctx, sandbox, principal.Scope, principal.ID, grantID, operation)
			}
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(payment)
		},
	}
	cmd.Flags().StringVar(&grant, "grant", "", "Grant UUID returned by payment authorization")
	cmd.Flags().BoolVar(&create, "create", false, "Create or read the original unconfirmed Stripe sandbox payment")
	cmd.Flags().StringVar(&operation, "operation", "prepare", "Checkout operation: prepare, status, create, confirm or capture")
	return cmd
}
