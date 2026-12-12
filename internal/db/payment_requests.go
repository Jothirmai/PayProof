package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

var ErrPaymentOutcomeUnknown = errors.New("payment outcome unknown; reconcile before creating another payment")

type paymentRequestRow struct {
	Fingerprint    string
	ProviderID     string
	CreationState  string
	WireGuarded    bool
	FirstAttemptAt time.Time
}

type paymentRequestLookup interface {
	FindPaymentByRequestKey(context.Context, string) (provider.PaymentSnapshot, bool, error)
}

type paymentRequestReadback interface {
	FindPaymentInCreationWindow(context.Context, string, time.Time, time.Time) (provider.PaymentSnapshot, bool, error)
	RetrievePaymentWithRequestKey(context.Context, string, string) (provider.PaymentSnapshot, error)
}

type checkoutEventHint struct {
	eventID, accountID string
}

type paymentRequestProvider interface {
	CreatePayment(context.Context, provider.CreatePaymentRequest) (provider.PaymentSnapshot, error)
	RetrievePayment(context.Context, string) (provider.PaymentSnapshot, error)
}

// RequestPayment is for providers that guarantee at least 24 hours of
// idempotency. The caller must use one provider account for this request store.
func (d *DB) RequestPayment(ctx context.Context, api paymentRequestProvider, request provider.CreatePaymentRequest) (provider.PaymentSnapshot, error) {
	return d.requestPayment(ctx, api, request, nil)
}

func (d *DB) requestPayment(ctx context.Context, api paymentRequestProvider, request provider.CreatePaymentRequest, boundary func(string)) (provider.PaymentSnapshot, error) {
	if strings.HasPrefix(request.IdempotencyKey, payProofCheckoutKeyPrefix) {
		return provider.PaymentSnapshot{}, ErrPayProofGrant
	}
	if _, err := uuid.Parse(request.IntentID); err == nil {
		if err := rejectPayProofCheckout(d.WithContext(ctx), request.IntentID); err != nil {
			return provider.PaymentSnapshot{}, err
		}
	}
	return d.requestPaymentWithWirePolicy(ctx, api, request, boundary, false, true, false, false, checkoutEventHint{})
}

func (d *DB) requestPaymentWithWirePolicy(ctx context.Context, api paymentRequestProvider, request provider.CreatePaymentRequest, boundary func(string), guarded, canStart, replay, reconcileOnly bool, hint checkoutEventHint) (provider.PaymentSnapshot, error) {
	var snapshot provider.PaymentSnapshot
	if request.IdempotencyKey == "" || len(request.IdempotencyKey) > 255 || request.AmountMinor <= 0 || request.Currency == "" {
		return snapshot, fmt.Errorf("valid idempotency key, amount and currency required")
	}
	fingerprint, err := paymentRequestFingerprint(request)
	if err != nil {
		return snapshot, err
	}
	conn := d.WithContext(ctx)
	var claimed bool
	if canStart {
		// Initialize the fingerprint and retry window durably before calling the
		// provider. A process interruption cannot erase the key or its first use.
		insert := conn.Exec(`
        INSERT INTO payment_requests (request_key, request_fingerprint, first_attempt_at, creation_state, checkout_wire_guarded)
        VALUES (?, ?, clock_timestamp(), 'prepared', ?) ON CONFLICT DO NOTHING
    `, request.IdempotencyKey, fingerprint, guarded)
		if insert.Error != nil {
			return snapshot, insert.Error
		}
		if boundary != nil && insert.RowsAffected == 1 {
			boundary("prepared")
		}
		// Commit send ownership before entering provider I/O. A restart can claim a
		// prepared request. A guarded claim can also recover a proven unsent request.
		claim := conn.Exec(`UPDATE payment_requests
		SET creation_state='possibly_sent', creation_claimed_at=clock_timestamp()
		WHERE request_key=? AND request_fingerprint=? AND creation_state='prepared'
		  AND first_attempt_at > clock_timestamp()-interval '23 hours'`, request.IdempotencyKey, fingerprint)
		if claim.Error != nil {
			return snapshot, claim.Error
		}
		claimed = claim.RowsAffected == 1
		if boundary != nil && claimed {
			boundary("possibly_sent")
		}
	}
	var outcome error
	err = conn.Transaction(func(tx *gorm.DB) error {
		var row paymentRequestRow
		result := tx.Raw(`
            SELECT request_fingerprint AS fingerprint, COALESCE(provider_payment_id, '') AS provider_id, creation_state,
				checkout_wire_guarded AS wire_guarded,first_attempt_at
                FROM payment_requests WHERE request_key = ? FOR UPDATE
        `, request.IdempotencyKey).Scan(&row)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("payment request row is missing")
		}
		if row.Fingerprint != fingerprint {
			return fmt.Errorf("idempotency key reused with different parameters")
		}
		inconclusive := func() error {
			outcome = ErrPaymentOutcomeUnknown
			return tx.Exec(`UPDATE payment_requests SET creation_state='provider_inconclusive'
				WHERE request_key=? AND creation_state='possibly_sent'`, request.IdempotencyKey).Error
		}
		escalate := func(reason string) error {
			if row.CreationState != "provider_confirmed" {
				if err := tx.Exec(`INSERT INTO checkout_reconciliation_escalations(request_key,reason)
					VALUES (?,?) ON CONFLICT DO NOTHING`, request.IdempotencyKey, reason).Error; err != nil {
					return err
				}
			}
			return inconclusive()
		}
		canCreate := claimed && !row.WireGuarded
		if canStart && guarded && row.WireGuarded && row.ProviderID == "" && row.CreationState != "prepared" {
			// The request row serializes both the sender and recovery. A new
			// guarded request cannot have reached Stripe without a committed
			// wire gate. Older requests never qualify for this recovery path.
			if err := tx.Raw(`SELECT first_attempt_at<=clock_timestamp() AND first_attempt_at>clock_timestamp()-interval '23 hours'
			AND NOT EXISTS (SELECT 1 FROM managed_checkout_wire_evidence WHERE purchase_id=?)
			FROM payment_requests WHERE request_key=?`, request.IntentID, request.IdempotencyKey).Scan(&canCreate).Error; err != nil {
				return err
			}
		}
		if row.ProviderID != "" && hint.eventID == "" {
			snapshot, outcome = api.RetrievePayment(ctx, row.ProviderID)
		} else if row.CreationState == "prepared" {
			return inconclusive()
		} else if reconcileOnly {
			reader, ok := api.(paymentRequestReadback)
			if !ok {
				return inconclusive()
			}
			var gate struct{ CheckedAt, ObservedAt time.Time }
			read := tx.Raw(`SELECT COALESCE(w.checked_at,r.first_attempt_at) AS checked_at,clock_timestamp() AS observed_at
				FROM payment_requests r LEFT JOIN managed_checkout_wire_evidence w ON w.purchase_id=?
				WHERE r.request_key=? AND (w.checked_at IS NOT NULL OR (NOT r.checkout_wire_guarded
					AND r.creation_claimed_at IS NOT NULL))`, request.IntentID, request.IdempotencyKey).Scan(&gate)
			if read.Error != nil {
				return read.Error
			}
			if read.RowsAffected != 1 || row.FirstAttemptAt.IsZero() || gate.CheckedAt.Before(row.FirstAttemptAt) || gate.ObservedAt.Before(gate.CheckedAt) {
				return escalate("wire_window_unverified")
			}
			earliest := gate.CheckedAt.Add(-time.Minute)
			latest := minTime(gate.ObservedAt, row.FirstAttemptAt.Add(24*time.Hour))

			// Use an exact match from the complete provider list when available.
			// Otherwise, use retained signed creation events to discover IDs.
			// Neither path can create an object or infer nonacceptance.
			reason := "event_binding_unverified"
			if hint.eventID == "" && row.WireGuarded {
				candidate, found, err := reader.FindPaymentInCreationWindow(ctx, request.IdempotencyKey, earliest, latest)
				switch {
				case errors.Is(err, stripe.ErrConflictingCheckoutMarkers):
					return escalate("provider_binding_unverified")
				case err != nil:
					reason = "provider_read_failed"
				case !found:
					reason = "provider_list_empty"
				default:
					snapshot, outcome = reader.RetrievePaymentWithRequestKey(ctx, candidate.ProviderID, request.IdempotencyKey)
					if candidate.ProviderID == "" || candidate.AmountMinor != request.AmountMinor || candidate.Currency != request.Currency ||
						outcome != nil || snapshot.ProviderID != candidate.ProviderID || snapshot.CreatedAt.Before(earliest) || snapshot.CreatedAt.After(latest) {
						return escalate("provider_binding_unverified")
					}
				}
			}
			if snapshot.ProviderID == "" {
				candidate, err := findCheckoutFromSignedEvents(ctx, tx, reader, request, hint, earliest, latest)
				if err != nil {
					return escalate("event_binding_unverified")
				}
				if candidate.ProviderID == "" {
					return escalate(reason)
				}
				snapshot = candidate
			}
			if row.ProviderID != "" && row.ProviderID != snapshot.ProviderID {
				return escalate("event_binding_unverified")
			}
			row.ProviderID = snapshot.ProviderID
		} else if !canCreate {
			// A prior request may have reached Stripe. Search can lag and a
			// miss cannot distinguish an unsent request from an accepted one.
			lookup, ok := api.(paymentRequestLookup)
			if !ok {
				return inconclusive()
			}
			candidate, found, err := lookup.FindPaymentByRequestKey(ctx, request.IdempotencyKey)
			if err != nil {
				return inconclusive()
			}
			if found {
				if candidate.ProviderID == "" || candidate.AmountMinor != request.AmountMinor || candidate.Currency != request.Currency {
					return inconclusive()
				}
				row.ProviderID = candidate.ProviderID
				if reader, ok := api.(paymentRequestReadback); ok {
					snapshot, outcome = reader.RetrievePaymentWithRequestKey(ctx, row.ProviderID, request.IdempotencyKey)
					if outcome != nil {
						return escalate("provider_binding_unverified")
					}
				} else {
					snapshot, outcome = api.RetrievePayment(ctx, row.ProviderID)
				}
			} else if replay && row.WireGuarded {
				// The managed transport requires the original wire digest and
				// consumes an exclusive replay gate before sending the same key.
				_, deadline, err := readDispatchWindowAt(tx, request.IntentID, nil)
				if err != nil {
					return inconclusive()
				}
				mutationCtx, cancel := context.WithDeadline(ctx, deadline)
				defer cancel()
				snapshot, outcome = api.CreatePayment(mutationCtx, request)
			} else {
				return inconclusive()
			}
		} else {
			snapshot, outcome = api.CreatePayment(ctx, request)
		}
		if outcome != nil || snapshot.ProviderID == "" ||
			(row.ProviderID != "" && snapshot.ProviderID != row.ProviderID) ||
			snapshot.AmountMinor != request.AmountMinor || snapshot.Currency != request.Currency ||
			(request.ManualCapture && snapshot.CaptureMethod != "manual") ||
			(request.SandboxBankDebit && snapshot.CaptureMethod != "automatic") {
			return inconclusive()
		}
		if !claimed && row.ProviderID != "" && row.CreationState != "provider_confirmed" {
			if err := tx.Exec(`INSERT INTO checkout_creation_evidence(request_key,phase,provider_payment_id)
				VALUES (?,'reconciled',?)`, request.IdempotencyKey, snapshot.ProviderID).Error; err != nil {
				return err
			}
		}
		if row.CreationState != "provider_confirmed" {
			if err := tx.Exec("SET LOCAL synchronous_commit=on").Error; err != nil {
				return err
			}
		}
		if err := tx.Exec("UPDATE payment_requests SET provider_payment_id = ?, creation_state='provider_confirmed' WHERE request_key = ?",
			snapshot.ProviderID, request.IdempotencyKey).Error; err != nil {
			return err
		}
		if boundary != nil && row.CreationState != "provider_confirmed" {
			boundary("before_provider_binding_commit")
		}
		return nil
	})
	if err != nil {
		return provider.PaymentSnapshot{}, err
	}
	if outcome != nil {
		return provider.PaymentSnapshot{}, outcome
	}
	return snapshot, nil
}

const maxCheckoutEventCandidates = 8

func findCheckoutFromSignedEvents(ctx context.Context, tx *gorm.DB, reader paymentRequestReadback, request provider.CreatePaymentRequest,
	hint checkoutEventHint, earliest, latest time.Time) (provider.PaymentSnapshot, error) {
	var ids []string
	result := tx.Raw(`SELECT DISTINCT e.provider_payment_id FROM provider_events e JOIN inbox i ON i.provider_event_id=e.id
		WHERE e.provider='stripe' AND (?='' OR e.provider_event_id=?) AND e.stripe_account_id=?
		AND e.verified_signature AND e.origin='stripe_sandbox' AND length(e.stripe_snapshot_digest)=32
		AND e.event_type='payment_intent.created' AND e.provider_payment_id=e.provider_object_id
		AND e.object_amount_minor=? AND e.currency=? AND e.stripe_occurred_at BETWEEN ? AND ?
		AND NOT EXISTS (SELECT 1 FROM stripe_delivery_conflicts c WHERE c.provider_event_id=e.id)
		ORDER BY e.provider_payment_id LIMIT ?`, hint.eventID, hint.eventID, hint.accountID, request.AmountMinor, request.Currency,
		earliest, latest, maxCheckoutEventCandidates+1).Scan(&ids)
	if result.Error != nil {
		return provider.PaymentSnapshot{}, result.Error
	}
	if len(ids) > maxCheckoutEventCandidates {
		return provider.PaymentSnapshot{}, ErrPaymentOutcomeUnknown
	}
	var matched provider.PaymentSnapshot
	for _, id := range ids {
		snapshot, err := reader.RetrievePaymentWithRequestKey(ctx, id, request.IdempotencyKey)
		if hint.eventID == "" && errors.Is(err, stripe.ErrCheckoutMarkerMismatch) {
			continue
		}
		if err != nil || snapshot.ProviderID != id || snapshot.CreatedAt.Before(earliest) || snapshot.CreatedAt.After(latest) || matched.ProviderID != "" {
			return provider.PaymentSnapshot{}, ErrPaymentOutcomeUnknown
		}
		matched = snapshot
	}
	return matched, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func paymentRequestFingerprint(request provider.CreatePaymentRequest) (string, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
