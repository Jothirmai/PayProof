package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"intentguard.ai/internal/auth"
)

func newAgentCredentialCmd() *cobra.Command {
	root := &cobra.Command{Use: "credential", Short: "Rotate or revoke a scoped developer credential as the database owner"}
	var scope, principal string
	for _, operation := range []string{"rotate", "revoke"} {
		action := &cobra.Command{Use: operation, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			scopeID, scopeErr := uuid.Parse(scope)
			principalID, principalErr := uuid.Parse(principal)
			if scopeErr != nil || principalErr != nil || scopeID == uuid.Nil || principalID == uuid.Nil {
				return errors.New("provide scope and principal UUIDs")
			}
			dsn := os.Getenv("INTENTGUARD_DB_DSN")
			if dsn == "" {
				return errors.New("configure the database owner connection")
			}
			database, err := sql.Open("pgx", dsn)
			if err != nil {
				return errors.New("invalid database owner configuration")
			}
			defer database.Close()
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
			defer cancel()
			var owner bool
			if err := database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_class
				WHERE oid=to_regclass('at_principals') AND relowner=session_user::regrole)`).Scan(&owner); err != nil || !owner {
				return errors.New("credential administration requires a migrated database owner connection")
			}
			var changed sql.Result
			if operation == "rotate" {
				digest, err := auth.TokenDigest(os.Getenv("PAYPROOF_NEW_DEVELOPER_TOKEN"))
				if err != nil {
					return errors.New("configure PAYPROOF_NEW_DEVELOPER_TOKEN with a new random credential")
				}
				changed, err = database.ExecContext(ctx, `UPDATE at_principals SET token_digest=$1
					WHERE scope_id=$2 AND id=$3 AND disabled_at IS NULL`, digest[:], scopeID, principalID)
				if err != nil {
					return errors.New("credential rotation failed; verify the replacement is unique and has never been retired")
				}
			} else {
				changed, err = database.ExecContext(ctx, `UPDATE at_principals SET disabled_at=COALESCE(disabled_at,clock_timestamp())
					WHERE scope_id=$1 AND id=$2`, scopeID, principalID)
				if err != nil {
					return errors.New("credential revocation failed")
				}
			}
			if count, err := changed.RowsAffected(); err != nil || count != 1 {
				return errors.New("eligible principal was not found in the requested scope")
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{
				"scope_id": scopeID.String(), "principal_id": principalID.String(), "operation": operation,
			})
		}}
		action.Flags().StringVar(&scope, "scope", "", "Scope UUID")
		action.Flags().StringVar(&principal, "principal", "", "Principal UUID")
		root.AddCommand(action)
	}
	return root
}
