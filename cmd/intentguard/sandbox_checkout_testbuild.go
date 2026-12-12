//go:build intentguard_process_test

package main

import (
	"context"
	"fmt"
	"intentguard.ai/internal/db"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
	"os"
)

func legacySandboxCheckoutEnabled() bool { return os.Getenv("INTENTGUARD_TEST_LEGACY_FIXTURES") == "1" }

func approveOperatorQuote(ctx context.Context, database *db.DB, input db.QuoteApproval) (db.ApprovedQuote, error) {
	target := os.Getenv("INTENTGUARD_TEST_QUOTE_BARRIER")
	if target == "" {
		return database.ApproveQuote(ctx, input)
	}
	return database.ApproveQuoteTestBarrier(ctx, input, func(boundary string) error {
		if target != boundary {
			return nil
		}
		fmt.Println("barrier:" + boundary)
		var signal [1]byte
		_, err := os.Stdin.Read(signal[:])
		return err
	})
}

func configureProcessSandbox(s *stripe.SandboxProvider) error {
	if address := os.Getenv("INTENTGUARD_TEST_STRIPE_FIXTURE_URL"); address != "" {
		return s.UseLocalProcessFixture(address)
	}
	return nil
}

func requestOperatorCheckout(ctx context.Context, database *db.DB, api stripe.SandboxCheckout, purchase string, reconcileOnly bool) (provider.PaymentSnapshot, error) {
	boundary := os.Getenv("INTENTGUARD_TEST_CHECKOUT_BARRIER")
	if boundary == "" {
		if reconcileOnly {
			return database.ReconcileApprovedCheckout(ctx, api, purchase)
		}
		return database.RequestApprovedPayment(ctx, api, purchase)
	}
	return database.RequestApprovedPaymentTestBarrier(ctx, api, purchase, operatorBarrier(boundary), reconcileOnly)
}

func dispatchOperatorPayment(ctx context.Context, database *db.DB, api stripe.SandboxCheckout, purchase, operation string, amount int64) (provider.PaymentSnapshot, error) {
	boundary := os.Getenv("INTENTGUARD_TEST_DISPATCH_BARRIER")
	if boundary == "" {
		return database.DispatchApprovedPayment(ctx, api, purchase, operation, amount)
	}
	return database.DispatchApprovedPaymentTestBarrier(ctx, api, purchase, operation, amount, operatorBarrier(boundary))
}

func operatorBarrier(boundary string) func(string) {
	return func(phase string) {
		if boundary == phase {
			fmt.Println("barrier:" + phase)
			var signal [1]byte
			if _, err := os.Stdin.Read(signal[:]); err != nil {
				os.Exit(42)
			}
		}
	}
}
