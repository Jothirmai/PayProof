//go:build !intentguard_process_test

package main

import "intentguard.ai/internal/db"

func merchantAcceptance(database *db.DB) acceptEvent { return database.AcceptStripeEvent }

func merchantAddress(addr string) string { return addr }
