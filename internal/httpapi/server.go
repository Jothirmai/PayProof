package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"intentguard.ai/internal/auth"
	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/reconcile"
	"intentguard.ai/internal/telemetry"
	"intentguard.ai/web"
)

func Handler() http.Handler {
	return handler(nil)
}

func handler(agentDB *sql.DB) http.Handler {
	return configuredHandler(agentDB, nil)
}

func configuredHandler(agentDB *sql.DB, execute paymentExecutor) http.Handler {
	mux := http.NewServeMux()
	web.Register(mux)
	registerDashboard(mux, agentDB)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /v1/reconcile", func(w http.ResponseWriter, r *http.Request) {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		decoder.DisallowUnknownFields()
		var evidence reconcile.Evidence
		if err := decoder.Decode(&evidence); err != nil {
			http.Error(w, "invalid evidence JSON", http.StatusBadRequest)
			return
		}
		if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
			http.Error(w, "expected a single JSON document", http.StatusBadRequest)
			return
		}
		result, err := reconcile.Evaluate(evidence)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			log.Printf("write reconciliation response: %v", err)
		}
	})
	if agentDB != nil {
		registerSessions(mux, agentDB)
		registerIntents(mux, agentDB)
		registerApprovals(mux, agentDB)
		registerPayments(mux, agentDB)
		registerPaymentExecution(mux, agentDB, execute)
		registerReconciliations(mux, agentDB)
		registerVerificationRuns(mux, agentDB)
		registerUsage(mux, agentDB)
	}
	return telemetry.HTTP(mux)
}

func Serve(cfg *config.Config) error {
	stopTracing, err := telemetry.Setup("payproof-api")
	if err != nil {
		return err
	}
	defer stopTracing()
	var agentDB *sql.DB
	if dsn := os.Getenv("INTENTGUARD_AGENTTRUST_DB_DSN"); dsn != "" {
		database, err := sql.Open("pgx", dsn)
		if err != nil {
			return errors.New("invalid AgentTrust database configuration")
		}
		defer database.Close()
		database.SetMaxOpenConns(cfg.Database.MaxOpenConns)
		database.SetMaxIdleConns(cfg.Database.MaxIdleConns)
		database.SetConnMaxLifetime(cfg.Database.MaxLifetime)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var ready bool
		err = database.QueryRowContext(ctx, `SELECT
			to_regclass('at_principals') IS NOT NULL AND to_regclass('at_agents') IS NOT NULL
			AND to_regclass('at_sessions') IS NOT NULL AND to_regclass('at_session_audit') IS NOT NULL
			AND to_regclass('at_catalog_merchants') IS NOT NULL AND to_regclass('at_catalog_prices') IS NOT NULL
			AND to_regclass('at_intent_snapshots') IS NOT NULL AND to_regclass('at_approval_bindings') IS NOT NULL
			AND to_regclass('at_approval_revocations') IS NOT NULL
			AND to_regclass('at_payment_decisions') IS NOT NULL
			AND to_regclass('payproof_reconciliation_runs') IS NOT NULL
			AND to_regclass('at_tool_audit') IS NOT NULL
			AND to_regclass('payproof_execution_requests') IS NOT NULL
			AND to_regclass('at_reservation_status') IS NOT NULL
			AND to_regclass('payproof_usage_observations') IS NOT NULL`).Scan(&ready)
		cancel()
		if err != nil || !ready {
			return errors.New("could not open a migrated AgentTrust database")
		}
		agentDB = database
	}
	var execute paymentExecutor
	if os.Getenv("PAYPROOF_ENABLE_SANDBOX_HTTP_EXECUTION") == "1" {
		if agentDB == nil || os.Getenv("INTENTGUARD_DB_DSN") == "" {
			return errors.New("sandbox execution requires the workspace and an explicit operator database")
		}
		operatorConfig := *cfg
		operatorConfig.Database.DSN = os.Getenv("INTENTGUARD_DB_DSN")
		operatorConfig.LogLevel = "silent"
		operator, err := db.New(&operatorConfig)
		if err != nil {
			return errors.New("could not connect to sandbox operator database")
		}
		defer operator.Close()
		client, err := stripe.NewSandboxProvider(os.Getenv("STRIPE_TEST_SECRET_KEY"), os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"))
		if err != nil {
			return err
		}
		sandbox := stripe.SandboxCheckout{SandboxProvider: client}
		execute = func(ctx context.Context, p auth.Principal, grant uuid.UUID, operation string) (provider.PaymentSnapshot, error) {
			if operation == "create" {
				return operator.RequestPayProofCheckout(ctx, sandbox, p.Scope, p.ID, grant)
			}
			return operator.DispatchPayProofPayment(ctx, sandbox, p.Scope, p.ID, grant, operation)
		}
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", cfg.Server.Port))
	if err != nil {
		return err
	}
	defer listener.Close()
	server := &http.Server{
		Handler:           configuredHandler(agentDB, execute),
		ReadHeaderTimeout: cfg.Server.ReadTimeout,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
	}
	log.Printf("PayProof local API listening on %s", listener.Addr())
	return server.Serve(listener)
}
