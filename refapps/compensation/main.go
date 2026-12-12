package main

import (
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
	token := os.Getenv("INTENTGUARD_REFERENCE_EFFECT_TOKEN")
	if token == "" || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		log.Fatal("explicit database and reference effect token required")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatal("invalid reference effect configuration")
	}
	cfg.LogLevel = "silent"
	database, err := db.New(cfg)
	if err != nil {
		log.Fatal("could not open reference effect database")
	}
	defer database.Close()
	port := os.Getenv("INTENTGUARD_REFERENCE_EFFECT_PORT")
	if port == "" {
		port = "8091"
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()
	server := http.Server{Handler: effecthttp.Handler(db.ReferenceCompensation{Database: database}, token),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	log.Printf("reference compensation listening on %s", listener.Addr())
	log.Fatal(server.Serve(listener))
}
