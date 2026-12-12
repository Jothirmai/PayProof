package db

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"math/big"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/trace"
)

type disputeEvidenceProvider interface {
	AuthenticatedAccount(context.Context) (string, error)
	RetrieveDispute(context.Context, string) (provider.DisputeSnapshot, error)
}

type DisputeObservation struct {
	ID, Status, Reason, ProviderStatus string
	BalanceCount                       int
}

// DisputeHoldTrace reads the local hold and independently reconciled financial
// postings together. It does not infer a hold at the external destination.
func (d *DB) DisputeHoldTrace(ctx context.Context, purchase string) ([]trace.Event, error) {
	if _, err := uuid.Parse(purchase); err != nil {
		return nil, ErrQuoteMismatch
	}
	var rows []struct {
		DisputeID, PaymentID, Status, Payload string
	}
	if err := d.WithContext(ctx).Raw(`SELECT ds.dispute_id,a.provider_payment_id AS payment_id,ds.status,
		jsonb_build_object(
		 'dispute_id',ds.dispute_id,'charge',ds.charge_id,'account',q.stripe_account_id,'currency',ds.currency,'amount_minor',ds.amount_minor,
		 'active_local_entitlements',(SELECT count(*) FROM active_local_entitlements l WHERE l.purchase_id=q.purchase_id),
		 'capture_postings',(SELECT count(*) FROM ledger_entries l WHERE l.purchase_id=q.purchase_id AND l.source='stripe'
		    AND l.entry_type='capture' AND l.source_ref=a.provider_payment_id AND l.amount_minor=c.amount_minor AND l.currency=ds.currency),
		 'captured_minor',c.amount_minor,
		 'provider_balance_count',(SELECT count(*) FROM stripe_dispute_balance_entries b WHERE b.dispute_id=ds.dispute_id),
		 'gross_movement_minor',(SELECT sum(b.amount_minor) FROM stripe_dispute_balance_entries b WHERE b.dispute_id=ds.dispute_id AND b.currency=ds.currency),
		 'balance_currency_matches',(SELECT coalesce(bool_and(b.currency=ds.currency),false) FROM stripe_dispute_balance_entries b WHERE b.dispute_id=ds.dispute_id)
		)::text AS payload
		FROM stripe_disputes ds JOIN payment_attempts a ON a.id=ds.payment_attempt_id
		JOIN approved_quotes q ON q.purchase_id=a.purchase_id AND q.request_key=a.idempotency_key
		JOIN verified_fulfillment_capture_evidence c ON c.purchase_id=q.purchase_id AND c.payment_id=a.provider_payment_id AND c.charge_id=ds.charge_id
		WHERE q.purchase_id=? ORDER BY ds.dispute_id`, purchase).Scan(&rows).Error; err != nil {
		return nil, err
	}
	recorder := trace.NewRecorder(purchase, false)
	events := make([]trace.Event, 0, len(rows))
	for _, row := range rows {
		payload := json.RawMessage(row.Payload)
		digest := sha256.Sum256(payload)
		event, err := recorder.Record(trace.Event{EventType: trace.EventDisputeHoldSnapshot, Origin: trace.OriginMerchantObservation,
			ProviderObjectRef: row.PaymentID, LogicalPurchaseID: purchase, Status: row.Status, PayloadRedacted: payload, PayloadDigest: digest[:]})
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

// ReconcileDispute records provider settlement evidence. It deliberately does
// not reopen a revoked entitlement based only on a later provider snapshot.
func (d *DB) ReconcileDispute(ctx context.Context, api disputeEvidenceProvider, id string) (DisputeObservation, error) {
	var binding struct{ PaymentID, AccountID string }
	conn := d.WithContext(ctx)
	bound := conn.Raw(`
        SELECT a.provider_payment_id AS payment_id,q.stripe_account_id AS account_id
        FROM stripe_disputes dispute JOIN payment_attempts a ON a.id=dispute.payment_attempt_id
        JOIN approved_quotes q ON q.purchase_id=a.purchase_id WHERE dispute.dispute_id=?
    `, id).Scan(&binding)
	if bound.Error != nil {
		return DisputeObservation{}, bound.Error
	}
	if bound.RowsAffected != 1 {
		return DisputeObservation{}, ErrQuoteMismatch
	}
	account, accountErr := api.AuthenticatedAccount(ctx)
	var evidence provider.DisputeSnapshot
	var fetchErr error
	if accountErr == nil && account == binding.AccountID {
		evidence, fetchErr = api.RetrieveDispute(ctx, id)
	}
	observation := DisputeObservation{ID: uuid.NewString(), Status: "unresolved", Reason: "provider_unavailable"}
	err := conn.Transaction(func(tx *gorm.DB) error {
		a, found, err := lockStripeAttempt(tx, binding.PaymentID)
		if err != nil {
			return err
		}
		if !found || !a.QuoteMatches || a.AccountID != binding.AccountID {
			return ErrQuoteMismatch
		}
		var local struct {
			Status, ChargeID, Currency string
			AmountMinor                int64
		}
		r := tx.Raw("SELECT status,charge_id,currency,amount_minor FROM stripe_disputes WHERE dispute_id=? AND payment_attempt_id=? FOR UPDATE", id, a.ID).Scan(&local)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 1 {
			return ErrQuoteMismatch
		}
		known, _ := disputeStatus(evidence.Status)
		switch {
		case accountErr != nil || fetchErr != nil:
		case account != binding.AccountID:
			observation.Status, observation.Reason = "needs_review", "dispute_account_mismatch"
		case !known || evidence.ID != id || evidence.PaymentID != binding.PaymentID || evidence.ChargeID != a.ChargeID ||
			evidence.ChargeID != local.ChargeID || evidence.Currency != local.Currency || evidence.AmountMinor != local.AmountMinor:
			observation.Status, observation.Reason = "needs_review", "dispute_provider_binding_mismatch"
		default:
			observation.ProviderStatus = evidence.Status
			observation.Status, observation.Reason = "observed", "authenticated_balance_evidence"
			if local.Status != evidence.Status {
				observation.Status, observation.Reason = "needs_review", "dispute_status_requires_reconciliation"
			}
			if observation.Status == "observed" && len(evidence.Entries) == 0 {
				switch evidence.Status {
				case "needs_response", "under_review", "won", "lost", "appeal_needs_response", "appeal_under_review":
					observation.Status, observation.Reason = "unresolved", "dispute_balance_evidence_pending"
				}
			}
			valid, err := storeDisputeBalances(tx, id, evidence)
			if err != nil {
				return err
			}
			if !valid {
				observation.Status, observation.Reason = "needs_review", "conflicting_dispute_balance_evidence"
			} else {
				observation.BalanceCount = len(evidence.Entries)
			}
		}
		return tx.Exec(`
            INSERT INTO stripe_dispute_observations(id,dispute_id,provider_status,status,reason,balance_count)
            VALUES (?,?,NULLIF(?,''),?,?,?)
        `, observation.ID, id, observation.ProviderStatus, observation.Status, observation.Reason, observation.BalanceCount).Error
	})
	if err != nil {
		return DisputeObservation{}, err
	}
	return observation, nil
}

func storeDisputeBalances(tx *gorm.DB, id string, evidence provider.DisputeSnapshot) (bool, error) {
	seen := make(map[string]bool)
	for _, entry := range evidence.Entries {
		net := new(big.Int).Sub(big.NewInt(entry.AmountMinor), big.NewInt(entry.FeeMinor))
		if entry.ID == "" || seen[entry.ID] || len(entry.Currency) != 3 || entry.Category == "" ||
			(entry.SourceRef != id && entry.SourceRef != evidence.ChargeID) || !net.IsInt64() || net.Int64() != entry.NetMinor {
			return false, nil
		}
		seen[entry.ID] = true
	}
	if err := tx.SavePoint("dispute_balances").Error; err != nil {
		return false, err
	}
	for _, entry := range evidence.Entries {
		write := tx.Exec(`
            INSERT INTO stripe_dispute_balance_entries(balance_id,dispute_id,source_ref,currency,amount_minor,fee_minor,net_minor,category)
            VALUES (?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING
        `, entry.ID, id, entry.SourceRef, entry.Currency, entry.AmountMinor, entry.FeeMinor, entry.NetMinor, entry.Category)
		if write.Error != nil {
			return false, write.Error
		}
		if write.RowsAffected == 1 {
			continue
		}
		var matches int64
		err := tx.Raw(`
            SELECT count(*) FROM stripe_dispute_balance_entries WHERE balance_id=? AND dispute_id=? AND source_ref=?
            AND currency=? AND amount_minor=? AND fee_minor=? AND net_minor=? AND category=?
        `, entry.ID, id, entry.SourceRef, entry.Currency, entry.AmountMinor, entry.FeeMinor, entry.NetMinor, entry.Category).Scan(&matches).Error
		if err != nil {
			return false, err
		}
		if matches != 1 {
			return false, tx.RollbackTo("dispute_balances").Error
		}
	}
	return true, nil
}
