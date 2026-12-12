//go:build !intentguard_process_test

package main

import (
	"context"
	"intentguard.ai/internal/db"
)

func processInbox(ctx context.Context, database *db.DB) (bool, error) {
	return database.ProcessStripeInbox(ctx)
}

func processCompensation(ctx context.Context, database *db.DB, adapter db.CompensationAdapter) (bool, error) {
	return database.ProcessCompensation(ctx, adapter)
}

func processExternalFulfillment(ctx context.Context, database *db.DB, adapter db.FulfillmentAdapter) (bool, error) {
	return database.ProcessExternalFulfillment(ctx, adapter)
}
