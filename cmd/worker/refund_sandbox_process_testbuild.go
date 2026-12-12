//go:build intentguard_process_test

package main

import (
	"intentguard.ai/internal/provider/stripe"
	"os"
)

func configureRefundSandbox(s *stripe.SandboxProvider) error {
	if endpoint := os.Getenv("INTENTGUARD_TEST_STRIPE_FIXTURE_URL"); endpoint != "" {
		return s.UseLocalProcessFixture(endpoint)
	}
	return nil
}
