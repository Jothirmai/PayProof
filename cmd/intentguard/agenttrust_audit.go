package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"intentguard.ai/internal/agent"
	"intentguard.ai/internal/auth"
)

func newAgentAuditCmd() *cobra.Command {
	root := &cobra.Command{Use: "audit", Short: "Export, sign, and verify independently held audit checkpoints"}
	var session, keyFile, evidenceFile, checkpointFile, publicKey string
	export := &cobra.Command{Use: "export", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		id, err := uuid.Parse(session)
		if err != nil || id == uuid.Nil {
			return errors.New("provide a session UUID")
		}
		dsn := os.Getenv("INTENTGUARD_AGENTTRUST_DB_DSN")
		if dsn == "" {
			return errors.New("configure the workspace database connection")
		}
		database, err := sql.Open("pgx", dsn)
		if err != nil {
			return errors.New("invalid workspace database configuration")
		}
		defer database.Close()
		ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
		defer cancel()
		principal, err := auth.Authenticate(ctx, database, "Bearer "+os.Getenv("INTENTGUARD_AGENTTRUST_TOKEN"))
		if err != nil || principal.Role != auth.Auditor {
			return errors.New("a valid auditor credential is required")
		}
		result, err := agent.ExportAudit(ctx, database, principal, id)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}}
	export.Flags().StringVar(&session, "session", "", "Workspace session UUID")
	keygen := &cobra.Command{Use: "keygen", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if keyFile == "" {
			return errors.New("provide a new auditor private-key file")
		}
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(keyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, writeErr := fmt.Fprintln(f, hex.EncodeToString(private.Seed()))
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), hex.EncodeToString(public))
		return err
	}}
	keygen.Flags().StringVar(&keyFile, "private-key-file", "", "Write a new local Ed25519 seed file. Prints only the public key")
	seal := &cobra.Command{Use: "seal", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var evidence agent.AuditExport
		if err := readAuditFile(evidenceFile, &evidence); err != nil {
			return err
		}
		f, err := os.Open(keyFile)
		if err != nil {
			return err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, 128))
		if err != nil {
			return err
		}
		seed, err := hex.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return errors.New("invalid Ed25519 auditor seed")
		}
		checkpoint, err := agent.SealAudit(evidence, ed25519.NewKeyFromSeed(seed), time.Now())
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(checkpoint)
	}}
	seal.Flags().StringVar(&keyFile, "private-key-file", "", "Auditor-held Ed25519 seed file")
	seal.Flags().StringVar(&evidenceFile, "evidence", "", "Unsigned audit export")
	verify := &cobra.Command{Use: "verify", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var evidence agent.AuditExport
		var checkpoint agent.AuditCheckpoint
		if err := readAuditFile(evidenceFile, &evidence); err != nil {
			return err
		}
		if err := readAuditFile(checkpointFile, &checkpoint); err != nil {
			return err
		}
		public, err := hex.DecodeString(publicKey)
		if err != nil || len(public) != ed25519.PublicKeySize {
			return errors.New("provide the trusted Ed25519 public key in hexadecimal")
		}
		if err := agent.VerifyAudit(evidence, checkpoint, ed25519.PublicKey(public)); err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "Audit checkpoint and both evidence streams verified.")
		return err
	}}
	verify.Flags().StringVar(&evidenceFile, "evidence", "", "Audit export to verify")
	verify.Flags().StringVar(&checkpointFile, "checkpoint", "", "Independently retained signed checkpoint")
	verify.Flags().StringVar(&publicKey, "public-key", "", "Trusted Ed25519 auditor public key in hexadecimal")
	root.AddCommand(export, keygen, seal, verify)
	return root
}

func readAuditFile(path string, output any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	decoder := json.NewDecoder(io.LimitReader(f, 4<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("expected one audit JSON document")
	}
	return nil
}
