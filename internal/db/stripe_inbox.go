package db

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/telemetry"
)

var ErrStripeEventConflict = errors.New("Stripe event ID was reused with different evidence")

// AcceptStripeEvent records authenticated evidence and its inbox entry atomically.
func (d *DB) AcceptStripeEvent(ctx context.Context, event provider.ProviderEvent) error {
	return d.acceptStripeEvent(ctx, event, nil)
}

func (d *DB) acceptStripeEvent(ctx context.Context, event provider.ProviderEvent, beforeCommit func() error) error {
	if !event.VerifiedSignature || !event.TestMode || event.Origin != "stripe_sandbox" || event.EventID == "" {
		return fmt.Errorf("expected authenticated Stripe sandbox evidence")
	}
	ctx, span := telemetry.Start(ctx, "stripe.inbox.accept")
	defer span.End()
	telemetry.InboxCorrelation(span, event.EventID)
	conflict := false
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Require local WAL flush before acknowledging this transaction, even
		// when the role or session defaults to asynchronous commits.
		if err := tx.Exec("SET LOCAL synchronous_commit = on").Error; err != nil {
			return err
		}
		id := uuid.NewString()
		inserted := tx.Exec(`
            INSERT INTO provider_events
              (id, provider, provider_event_id, provider_payment_id, origin, verified_signature, payload_digest, received_at, event_type, payment_status, amount_received_minor, currency, provider_object_id, object_amount_minor, stripe_account_id, stripe_charge_id, stripe_occurred_at, stripe_snapshot_digest)
            VALUES (?, 'stripe', ?, NULLIF(?, ''), ?, true, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), ?, ?)
            ON CONFLICT (provider, provider_event_id) DO NOTHING
        `, id, event.EventID, event.PaymentID, event.Origin, event.PayloadDigest, event.ReceivedAt, event.Type, event.PaymentStatus, event.AmountReceivedMinor, event.Currency, event.ProviderID, event.ObjectAmountMinor, event.AccountID, event.ChargeID, event.OccurredAt, event.SnapshotDigest)
		if inserted.Error != nil {
			return inserted.Error
		}
		if inserted.RowsAffected == 0 {
			var original struct {
				ID, AccountID                 string
				PayloadDigest, SnapshotDigest []byte
				Accepted                      bool
			}
			r := tx.Raw(`SELECT e.id,e.payload_digest,e.stripe_snapshot_digest AS snapshot_digest,
				COALESCE(e.stripe_account_id,'') AS account_id,i.provider_event_id IS NOT NULL AS accepted
				FROM provider_events e LEFT JOIN inbox i ON i.provider_event_id=e.id
				WHERE e.provider='stripe' AND e.provider_event_id=?`, event.EventID).Scan(&original)
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 1 {
				return fmt.Errorf("original Stripe event unavailable")
			}
			identical := bytes.Equal(original.PayloadDigest, event.PayloadDigest)
			equivalent := len(original.SnapshotDigest) > 0 && bytes.Equal(original.SnapshotDigest, event.SnapshotDigest)
			if original.AccountID == event.AccountID && (identical || equivalent) {
				if !original.Accepted {
					return fmt.Errorf("original Stripe event has no durable inbox entry")
				}
				if !identical {
					if err := tx.Exec(`INSERT INTO stripe_equivalent_deliveries(provider_event_id,received_digest) VALUES (?,?) ON CONFLICT DO NOTHING`,
						original.ID, event.PayloadDigest).Error; err != nil {
						return err
					}
				}
				return tx.Exec("UPDATE provider_events SET duplicate_deliveries=duplicate_deliveries+1 WHERE id=?", original.ID).Error
			}
			conflict = true
			return tx.Exec("INSERT INTO stripe_delivery_conflicts(provider_event_id,received_digest) VALUES (?,?) ON CONFLICT DO NOTHING",
				original.ID, event.PayloadDigest).Error
		}
		if err := tx.Exec("INSERT INTO inbox (provider_event_id, processing_state) VALUES (?, 'queued')", id).Error; err != nil {
			return err
		}
		if beforeCommit != nil {
			return beforeCommit()
		}
		return nil
	})
	if err == nil && conflict {
		return ErrStripeEventConflict
	}
	return err
}
