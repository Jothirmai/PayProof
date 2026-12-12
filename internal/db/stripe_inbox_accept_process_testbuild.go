//go:build intentguard_process_test

package db

import (
	"context"

	"intentguard.ai/internal/provider"
)

func (d *DB) AcceptStripeEventAtCommit(ctx context.Context, event provider.ProviderEvent, beforeCommit func() error) error {
	return d.acceptStripeEvent(ctx, event, beforeCommit)
}
