package main

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"intentguard.ai/internal/telemetry"
)

type acceptEvent func(context.Context, provider.ProviderEvent) error

func webhookHandler(verifier *stripe.WebhookVerifier, accept acceptEvent) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			slog.Warn("stripe webhook rejected", "http_status", http.StatusBadRequest, "reason", "body_read_failed")
			http.Error(w, "could not read webhook", http.StatusBadRequest)
			return
		}
		event, err := verifier.VerifyAndDecodeWebhook(raw, r.Header.Get("Stripe-Signature"))
		if err != nil {
			slog.Warn("stripe webhook rejected", "http_status", http.StatusBadRequest, "reason", err.Error())
			http.Error(w, "invalid test-mode webhook", http.StatusBadRequest)
			return
		}
		if err := accept(r.Context(), event); err != nil {
			if errors.Is(err, db.ErrStripeEventConflict) {
				slog.Warn("stripe webhook conflict", "event_id", event.EventID, "event_type", event.Type, "http_status", http.StatusConflict)
				http.Error(w, "conflicting webhook evidence", http.StatusConflict)
				return
			}
			slog.Error("stripe webhook persistence failed", "event_id", event.EventID, "event_type", event.Type, "http_status", http.StatusServiceUnavailable)
			http.Error(w, "could not persist webhook", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		slog.Info("stripe webhook accepted", "event_id", event.EventID, "event_type", event.Type, "http_status", http.StatusNoContent)
	}
}

func main() {
	stopTracing, err := telemetry.Setup("payproof-webhook-ingress")
	if err != nil {
		log.Fatal(err)
	}
	defer stopTracing()
	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatal(err)
	}
	verifier, err := stripe.NewWebhookVerifier(os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_SECRET"), 5*time.Minute)
	if err != nil {
		log.Fatal(err)
	}
	verifier, err = verifier.WithDirectAccount(os.Getenv("INTENTGUARD_STRIPE_WEBHOOK_DIRECT_ACCOUNT"))
	if err != nil {
		log.Fatal(err)
	}
	database, err := db.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer database.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/webhooks/stripe", webhookHandler(verifier, merchantAcceptance(database)))
	server := &http.Server{
		Addr: "127.0.0.1:8090", Handler: telemetry.HTTP(mux), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
	}
	listener, err := net.Listen("tcp", merchantAddress(server.Addr))
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()
	log.Printf("Stripe test-mode webhook inbox listening on %s", listener.Addr())
	log.Fatal(server.Serve(listener))
}
