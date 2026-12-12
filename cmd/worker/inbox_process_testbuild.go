//go:build intentguard_process_test

package main

import (
	"context"
	"fmt"
	"os"
	"sync"

	"intentguard.ai/internal/db"
)

var startGate sync.Once

func processInbox(ctx context.Context, database *db.DB) (bool, error) {
	if os.Getenv("INTENTGUARD_TEST_LEGACY_FIXTURES") == "1" {
		database.EnableSandboxFixtures()
	}
	var gateErr error
	if os.Getenv("INTENTGUARD_TEST_START_GATE") == "1" {
		startGate.Do(func() {
			fmt.Println("barrier:worker_ready")
			var signal [1]byte
			_, gateErr = os.Stdin.Read(signal[:])
		})
		if gateErr != nil {
			return false, gateErr
		}
	}
	target := os.Getenv("INTENTGUARD_TEST_BARRIER")
	if target == "claim_skipped" {
		processed, err := database.ProcessStripeInbox(ctx)
		if !processed && err == nil {
			fmt.Println("barrier:claim_skipped")
			var signal [1]byte
			_, err = os.Stdin.Read(signal[:])
		}
		return processed, err
	}
	if target == "" {
		return database.ProcessStripeInbox(ctx)
	}
	return database.ProcessStripeInboxTestBarrier(ctx, func(boundary string) error {
		if boundary != target {
			return nil
		}
		fmt.Println("barrier:" + boundary)
		var signal [1]byte
		_, err := os.Stdin.Read(signal[:])
		return err
	})
}

func processCompensation(ctx context.Context, database *db.DB, adapter db.CompensationAdapter) (bool, error) {
	target := os.Getenv("INTENTGUARD_TEST_COMPENSATION_BARRIER")
	if target == "" {
		return database.ProcessCompensation(ctx, adapter)
	}
	return database.ProcessCompensationTestBarrier(ctx, adapter, func(boundary string) error {
		if boundary != target {
			return nil
		}
		fmt.Println("barrier:" + boundary)
		var signal [1]byte
		_, err := os.Stdin.Read(signal[:])
		return err
	})
}

func processExternalFulfillment(ctx context.Context, database *db.DB, adapter db.FulfillmentAdapter) (bool, error) {
	target := os.Getenv("INTENTGUARD_TEST_EXTERNAL_FULFILLMENT_BARRIER")
	if target == "" {
		return database.ProcessExternalFulfillment(ctx, adapter)
	}
	return database.ProcessExternalFulfillmentTestBarrier(ctx, adapter, func(boundary string) error {
		if boundary != target {
			return nil
		}
		fmt.Println("barrier:" + boundary)
		var signal [1]byte
		_, err := os.Stdin.Read(signal[:])
		return err
	})
}
