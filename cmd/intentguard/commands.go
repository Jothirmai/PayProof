package main

import (
	"encoding/json"
	"fmt"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/httpapi"
	"intentguard.ai/internal/reconcile"
	"intentguard.ai/internal/report"
	"intentguard.ai/internal/scheduler"
	"io"
	"os"

	"github.com/spf13/cobra"
)

func newReplayCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "replay <counterexample.json>",
		Short: "Reproduce a modeled invariant failure",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			artifact, err := readCounterexample(args[0])
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(artifact)
		},
	}
}

func newRegressCmd() *cobra.Command {
	group := &cobra.Command{Use: "regression"}
	var artifactPath, out string
	generate := &cobra.Command{
		Use:   "generate --artifact <counterexample.json> --out <file_test.go>",
		Short: "Generate a Go test for the fixed local model",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			artifact, err := readCounterexample(artifactPath)
			if err != nil {
				return err
			}
			source, err := scheduler.FulfillmentRegression(artifact.Steps, artifact.Model)
			if err != nil {
				return err
			}
			return os.WriteFile(out, source, 0600)
		},
	}
	generate.Flags().StringVar(&artifactPath, "artifact", "", "Counterexample JSON")
	generate.Flags().StringVar(&out, "out", "", "Destination Go test file")
	_ = generate.MarkFlagRequired("artifact")
	_ = generate.MarkFlagRequired("out")
	group.AddCommand(generate)
	return group
}

func readCounterexample(path string) (scheduler.Counterexample, error) {
	var artifact scheduler.Counterexample
	if err := readJSON(path, &artifact); err != nil {
		return artifact, err
	}
	if artifact.Version != scheduler.FulfillmentModelVersion {
		return artifact, fmt.Errorf("unsupported model version %q", artifact.Version)
	}
	transitions, violation, err := artifact.Model.Replay(artifact.Steps)
	if err != nil {
		return artifact, err
	}
	if violation == nil || violation.InvariantID != artifact.Violation.InvariantID ||
		(artifact.Fingerprint != "" && scheduler.FulfillmentFingerprint(*violation) != artifact.Fingerprint) {
		return artifact, fmt.Errorf("counterexample did not reproduce")
	}
	artifact.Transitions = transitions
	artifact.Violation = *violation
	return artifact, nil
}

func newReconcileCmd() *cobra.Command {
	var purchaseID, evidencePath string
	var enqueue bool
	cmd := &cobra.Command{
		Use:   "reconcile --evidence <snapshot.json>",
		Short: "Reconcile a logical purchase across four evidence planes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var evidence reconcile.Evidence
			if err := readJSON(evidencePath, &evidence); err != nil {
				return err
			}
			if purchaseID != "" && evidence.PurchaseID != purchaseID {
				return fmt.Errorf("purchase ID does not match evidence")
			}
			if enqueue {
				cfg, err := config.FromEnv()
				if err != nil {
					return err
				}
				database, err := db.New(cfg)
				if err != nil {
					return err
				}
				defer database.Close()
				id, err := database.EnqueueReconciliation(cmd.Context(), evidence)
				if err != nil {
					return err
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"job_id": id})
			}
			result, err := reconcile.Evaluate(evidence)
			if err != nil {
				return err
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			return encoder.Encode(result)
		},
	}
	cmd.Flags().StringVar(&purchaseID, "purchase", "", "Expected logical purchase ID")
	cmd.Flags().StringVar(&evidencePath, "evidence", "", "JSON evidence snapshot")
	cmd.Flags().BoolVar(&enqueue, "enqueue", false, "Queue evaluation in PostgreSQL")
	_ = cmd.MarkFlagRequired("evidence")
	return cmd
}

func newJobStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "job-status <id>",
		Short: "Read a queued reconciliation job and its result",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.FromEnv()
			if err != nil {
				return err
			}
			database, err := db.New(cfg)
			if err != nil {
				return err
			}
			defer database.Close()
			result, err := database.ReconciliationStatus(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		},
	}
}

func newReportCmd() *cobra.Command {
	var format, out, input string
	cmd := &cobra.Command{
		Use:   "report --input <run.json> --format html --out <report.html>",
		Short: "Export a verification result as JSON, HTML, or SARIF",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var result report.RunResult
			if err := readJSON(input, &result); err != nil {
				return err
			}
			if result.RunID == "" {
				return fmt.Errorf("input has no run ID")
			}
			return report.NewGenerator().Write(result, report.Format(format), out)
		},
	}
	cmd.Flags().StringVar(&input, "input", "", "Verification result JSON")
	cmd.Flags().StringVar(&format, "format", "json", "Report format: json, html, sarif")
	cmd.Flags().StringVar(&out, "out", "", "Output file path")
	_ = cmd.MarkFlagRequired("input")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

func readJSON(path string, value interface{}) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return fmt.Errorf("expected a single JSON document")
	}
	return nil
}

func newServeCmd() *cobra.Command {
	var port string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the local reconciliation API",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if port != "" {
				cfg.Server.Port = port
			}
			return httpapi.Serve(cfg)
		},
	}
	cmd.Flags().StringVar(&port, "port", "", "Loopback API port")
	return cmd
}
