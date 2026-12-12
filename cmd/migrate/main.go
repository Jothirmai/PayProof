package main

import (
	"context"
	"log"
	"os"
	"time"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/migrations"
)

func main() {
	if os.Getenv("INTENTGUARD_DB_DSN") == "" {
		log.Fatal("set INTENTGUARD_DB_DSN explicitly before migrating")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		log.Fatal("invalid database configuration")
	}
	cfg.LogLevel = "silent"
	connection, err := db.New(cfg)
	if err != nil {
		log.Fatal("could not connect to database")
	}
	defer connection.Close()
	pool, err := connection.DB.DB()
	if err != nil {
		log.Fatal("could not read database pool")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := migrations.Apply(ctx, pool); err != nil {
		log.Fatal(err)
	}
	log.Print("database migrations verified")
}
