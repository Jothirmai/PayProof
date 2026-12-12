//go:build intentguard_process_test

package db

import (
	"context"
	"intentguard.ai/internal/provider"
)

func (d *DB) RequestApprovedPaymentTestBarrier(ctx context.Context, api quoteProvider, purchase string, hook func(string), reconcileOnly bool) (provider.PaymentSnapshot, error) {
	return d.requestApprovedPayment(ctx, api, purchase, hook, false, reconcileOnly, "")
}

func (d *DB) DispatchApprovedPaymentTestBarrier(ctx context.Context, api authorizedDispatchProvider, purchase, operation string, amount int64, hook func(string)) (provider.PaymentSnapshot, error) {
	return d.dispatchApprovedPayment(ctx, api, purchase, operation, amount, nil, hook)
}

func (d *DB) ProcessStripeInboxTestBarrier(ctx context.Context, hook func(string) error) (bool, error) {
	return d.processStripeInbox(ctx, hook)
}

func (d *DB) ProcessCompensationTestBarrier(ctx context.Context, adapter CompensationAdapter, hook func(string) error) (bool, error) {
	return d.processCompensation(ctx, adapter, hook)
}

// EnableSandboxFixtures is available only to test-tag binaries.
func (d *DB) EnableSandboxFixtures() { d.allowSandboxFixtures = true }

func (d *DB) ApproveQuoteTestBarrier(ctx context.Context, input QuoteApproval, hook func(string) error) (ApprovedQuote, error) {
	return d.approveQuote(ctx, input, hook)
}

func (d *DB) ProcessExternalFulfillmentTestBarrier(ctx context.Context, adapter FulfillmentAdapter, hook func(string) error) (bool, error) {
	return d.processExternalFulfillment(ctx, adapter, hook)
}
