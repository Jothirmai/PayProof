package main

import (
	"log"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/httpapi"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if err := httpapi.Serve(cfg); err != nil {
		log.Fatalf("server: %v", err)
	}
}
