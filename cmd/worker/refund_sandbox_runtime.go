//go:build !intentguard_process_test

package main

import "intentguard.ai/internal/provider/stripe"

func configureRefundSandbox(*stripe.SandboxProvider) error { return nil }
