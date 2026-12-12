//go:build !intentguard_process_test

package main

import (
	"context"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

func legacySandboxCheckoutEnabled() bool { return false }

func approveOperatorQuote(ctx context.Context, database *db.DB, input db.QuoteApproval) (db.ApprovedQuote, error) {
	return database.ApproveQuote(ctx, input)
}

func configureProcessSandbox(_ *stripe.SandboxProvider) error { return nil }

func requestOperatorCheckout(ctx context.Context, database *db.DB, api stripe.SandboxCheckout, purchase string, reconcileOnly bool) (provider.PaymentSnapshot, error) {
	if reconcileOnly {
		return database.ReconcileApprovedCheckout(ctx, api, purchase)
	}
	return database.RequestApprovedPayment(ctx, api, purchase)
}

func dispatchOperatorPayment(ctx context.Context, database *db.DB, api stripe.SandboxCheckout, purchase, operation string, amount int64) (provider.PaymentSnapshot, error) {
	return database.DispatchApprovedPayment(ctx, api, purchase, operation, amount)
}
