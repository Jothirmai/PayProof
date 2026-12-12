package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/effecthttp"
)

func main() {
	dsn, token := os.Getenv("INTENTGUARD_REFERENCE_FULFILLMENT_DSN"), os.Getenv("INTENTGUARD_REFERENCE_FULFILLMENT_TOKEN")
	if dsn == "" || token == "" {
		log.Fatal("explicit destination database and token required")
	}
	cfg, err := config.Load()
	if err != nil {
		log.Fatal("invalid fulfillment configuration")
	}
	cfg.LogLevel = "silent"
	cfg.Database.DSN = dsn
	database, err := db.New(cfg)
	if err != nil {
		log.Fatal("could not open independent fulfillment database")
	}
	defer database.Close()
	coordinatorDSN := os.Getenv("INTENTGUARD_DB_DSN")
	if coordinatorDSN == "" {
		log.Fatal("explicit authorization coordinator database required")
	}
	cfg.Database.DSN = coordinatorDSN
	coordinator, err := db.New(cfg)
	if err != nil {
		log.Fatal("could not open fulfillment authorization coordinator")
	}
	defer coordinator.Close()
	store := effecthttp.FulfillmentStore{DB: database.DB, GrantAuthorized: coordinator.ExternalGrantAuthorized, RestoreAuthorized: coordinator.ExternalRestoreAuthorized,
		RestoredRevocationAuthorized: coordinator.ExternalRestoredRevocationAuthorized}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := store.Init(ctx); err != nil {
		cancel()
		log.Fatal("could not initialize fulfillment storage")
	}
	cancel()
	port := os.Getenv("INTENTGUARD_REFERENCE_FULFILLMENT_PORT")
	if port == "" {
		port = "8092"
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()
	server := http.Server{Handler: effecthttp.FulfillmentHandler(store, token), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	log.Printf("reference fulfillment listening on %s", listener.Addr())
	log.Fatal(server.Serve(listener))
}
