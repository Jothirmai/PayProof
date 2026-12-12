//go:build intentguard_process_test

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
)

func merchantAcceptance(database *db.DB) acceptEvent {
	boundary := os.Getenv("INTENTGUARD_TEST_MERCHANT_ACK_BARRIER")
	if boundary == "" {
		return database.AcceptStripeEvent
	}
	var once sync.Once
	barrier := func() error {
		var err error
		once.Do(func() {
			fmt.Println("merchant_ack_barrier:" + boundary)
			_, err = io.ReadFull(os.Stdin, make([]byte, 1))
		})
		return err
	}
	return func(ctx context.Context, event provider.ProviderEvent) error {
		if boundary == "before_commit" {
			return database.AcceptStripeEventAtCommit(ctx, event, barrier)
		}
		if err := database.AcceptStripeEvent(ctx, event); err != nil {
			return err
		}
		return barrier()
	}
}

func merchantAddress(addr string) string {
	if os.Getenv("INTENTGUARD_TEST_EPHEMERAL_PORT") == "1" {
		return "127.0.0.1:0"
	}
	return addr
}
