package db

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
)

type captureEvidenceProvider interface {
	AuthenticatedAccount(context.Context) (string, error)
	RetrieveCapturedCharge(context.Context, string) (provider.CapturedCharge, error)
}

type settlementEvidenceProvider interface {
	RetrieveChargeSettlement(context.Context, string, provider.CapturedCharge) (provider.ChargeSettlement, error)
}

type ProviderLedgerObservation struct {
	ID, Status, Reason                 string
	QuiescenceStatus, QuiescenceReason string
	ProviderNetMinor                   *int64
	LocalNetMinor                      int64
}

// ReconcileCapturedPurchase records an observation without changing financial
// or fulfillment state. A provider outage is evidence of an unresolved check.
func (d *DB) ReconcileCapturedPurchase(ctx context.Context, api captureEvidenceProvider, purchase string) (ProviderLedgerObservation, error) {
	var observation ProviderLedgerObservation
	if _, err := uuid.Parse(purchase); err != nil {
		return observation, ErrQuoteMismatch
	}
	conn := d.WithContext(ctx)
	var binding struct{ PaymentID, AccountID string }
	selected := conn.Raw(`
        SELECT a.provider_payment_id AS payment_id,q.stripe_account_id AS account_id
        FROM approved_quotes q JOIN payment_attempts a ON a.purchase_id=q.purchase_id AND a.idempotency_key=q.request_key
        WHERE q.purchase_id=? AND a.provider='stripe' AND a.provider_payment_id IS NOT NULL
    `, purchase).Scan(&binding)
	if selected.Error != nil {
		return observation, selected.Error
	}
	if selected.RowsAffected != 1 {
		return observation, ErrQuoteMismatch
	}
	account, accountErr := api.AuthenticatedAccount(ctx)
	var charge provider.CapturedCharge
	var fetchErr error
	var settlement *provider.ChargeSettlement
	if accountErr == nil && account == binding.AccountID {
		charge, fetchErr = api.RetrieveCapturedCharge(ctx, binding.PaymentID)
		if reader, ok := api.(settlementEvidenceProvider); ok && fetchErr == nil {
			if evidence, err := reader.RetrieveChargeSettlement(ctx, binding.PaymentID, charge); err == nil {
				settlement = &evidence
			}
		}
	}
	err := conn.Transaction(func(tx *gorm.DB) error {
		a, found, err := lockStripeAttempt(tx, binding.PaymentID)
		if err != nil {
			return err
		}
		if !found || a.PurchaseID != purchase || !a.QuoteMatches || a.AccountID != binding.AccountID {
			return ErrQuoteMismatch
		}
		var ledger struct {
			Net           int64
			WrongCurrency int64
			Captures      int64
			WrongPostings int64
		}
		if err := tx.Raw(`
            SELECT COALESCE(sum(l.amount_minor),0) AS net,count(*) FILTER (WHERE l.currency<>?) AS wrong_currency,
                count(*) FILTER (WHERE l.entry_type='capture') AS captures,
                count(*) FILTER (WHERE NOT (
                    (l.entry_type='capture' AND l.source_ref=? AND l.amount_minor=?) OR
                    (l.entry_type IN ('refund','refund_failure') AND EXISTS (
                        SELECT 1 FROM stripe_refunds r WHERE r.provider_refund_id=l.source_ref
                            AND r.payment_attempt_id=? AND r.currency=l.currency AND (
                                (r.state='succeeded' AND l.entry_type='refund' AND l.amount_minor=-r.amount_minor)
                                OR (r.state='failed' AND EXISTS (
                                    SELECT 1 FROM stripe_refund_failure_reconciliations f WHERE f.refund_id=r.provider_refund_id
                                    AND f.purchase_id=l.purchase_id AND f.amount_minor=r.amount_minor AND f.credit_id IS NOT NULL
                                    AND ((l.entry_type='refund_failure' AND l.amount_minor=r.amount_minor AND EXISTS (
                                          SELECT 1 FROM ledger_entries debit WHERE debit.purchase_id=l.purchase_id AND debit.source='stripe'
                                          AND debit.source_ref=l.source_ref AND debit.entry_type='refund' AND debit.amount_minor=-r.amount_minor AND debit.currency=l.currency))
                                      OR (l.entry_type='refund' AND l.amount_minor=-r.amount_minor AND EXISTS (
                                          SELECT 1 FROM ledger_entries credit WHERE credit.purchase_id=l.purchase_id AND credit.source='stripe'
                                          AND credit.source_ref=l.source_ref AND credit.entry_type='refund_failure' AND credit.amount_minor=r.amount_minor AND credit.currency=l.currency)))
                                ))
                            )
                    ))
                )) AS wrong_postings
            FROM ledger_entries l WHERE l.purchase_id=? AND l.source='stripe'
        `, a.Currency, binding.PaymentID, a.CaptureMinor, a.ID, purchase).Scan(&ledger).Error; err != nil {
			return err
		}
		observation = ProviderLedgerObservation{ID: uuid.NewString(), Status: "unresolved", Reason: "provider_unavailable", LocalNetMinor: ledger.Net}
		switch {
		case accountErr != nil || fetchErr != nil:
		case account != binding.AccountID:
			observation.Status, observation.Reason = "needs_review", "provider_account_mismatch"
		case a.ChargeID == "" || a.AttemptState != "succeeded":
			observation.Reason = "local_capture_not_processed"
		default:
			var released int64
			if err := tx.Raw(`SELECT COALESCE(sum(amount_minor),0) FROM stripe_refund_balance_evidence
				WHERE payment_attempt_id=? AND category='partial_capture_reversal'`, a.ID).Scan(&released).Error; err != nil {
				return err
			}
			actualRefunded := charge.RefundedMinor - released
			net := charge.CapturedMinor - actualRefunded
			observation.ProviderNetMinor = &net
			if charge.ID != a.ChargeID || charge.Currency != a.Currency || charge.CapturedMinor != a.CaptureMinor ||
				actualRefunded < 0 || actualRefunded != a.RefundedMinor || net != ledger.Net || ledger.WrongCurrency != 0 ||
				ledger.Captures != 1 || ledger.WrongPostings != 0 {
				observation.Status, observation.Reason = "needs_review", "provider_ledger_mismatch"
			} else {
				observation.Status, observation.Reason = "matched", "provider_capture_and_refunds_match"
			}
		}
		observation.QuiescenceStatus, observation.QuiescenceReason = "unobserved", "provider_balance_evidence_unavailable"
		if settlement != nil {
			if observation.Status == "matched" {
				if err := checkSettlementQuiescence(ctx, tx, a, charge, *settlement, &observation); err != nil {
					return err
				}
			} else if observation.Status == "needs_review" {
				observation.QuiescenceStatus, observation.QuiescenceReason = "conflict", observation.Reason
			}
		}
		raw, err := json.Marshal(settlement)
		if err != nil {
			return err
		}
		return tx.Exec(`
            INSERT INTO provider_ledger_observations(id,purchase_id,status,reason,provider_net_minor,local_net_minor,
                quiescence_status,quiescence_reason,settlement_evidence)
            VALUES (?,?,?,?,?,?,?,?,NULLIF(CAST(? AS jsonb),'null'::jsonb))
        `, observation.ID, purchase, observation.Status, observation.Reason, observation.ProviderNetMinor, observation.LocalNetMinor,
			observation.QuiescenceStatus, observation.QuiescenceReason, string(raw)).Error
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ProviderLedgerObservation{}, err
	}
	return observation, nil
}

func checkSettlementQuiescence(ctx context.Context, tx *gorm.DB, attempt stripeAttempt, charge provider.CapturedCharge, evidence provider.ChargeSettlement, observation *ProviderLedgerObservation) error {
	type posting struct {
		ID      string
		Amount  int64
		Release bool
	}
	var rows []posting
	if err := tx.Raw(`SELECT provider_refund_id AS id,amount_minor AS amount,false AS release FROM stripe_refunds
		WHERE payment_attempt_id=? AND state='succeeded'
		UNION ALL SELECT refund_id,amount_minor,true FROM stripe_refund_balance_evidence
		WHERE payment_attempt_id=? AND category='partial_capture_reversal'`, attempt.ID, attempt.ID).Scan(&rows).Error; err != nil {
		return err
	}
	expected := make(map[string]posting, len(rows))
	valid := evidence.Capture.ID != "" && charge.BalanceID == evidence.Capture.ID && evidence.Capture.Source == charge.ID &&
		evidence.Capture.Currency == charge.Currency && evidence.Capture.Amount == charge.CapturedMinor && evidence.Capture.Category == "charge"
	for _, row := range rows {
		if _, duplicate := expected[row.ID]; duplicate {
			valid = false
		}
		expected[row.ID] = row
	}
	pending := evidence.Capture.Status == "pending"
	valid = valid && (pending || evidence.Capture.Status == "available")
	seenBalances := map[string]bool{evidence.Capture.ID: true}
	for _, refund := range evidence.Refunds {
		switch refund.Status {
		case "pending", "requires_action":
			pending = true
		case "failed", "canceled":
			debit, credit := refund.Balance, refund.FailureBalance
			if debit == nil && credit == nil {
				continue
			}
			if debit == nil || credit == nil {
				pending = true
				continue
			}
			if debit.ID == "" || credit.ID == "" || debit.ID == credit.ID || seenBalances[debit.ID] || seenBalances[credit.ID] ||
				debit.Source != refund.ID || credit.Source != refund.ID || debit.Currency != charge.Currency || credit.Currency != charge.Currency ||
				debit.Amount != -refund.Amount || credit.Amount != refund.Amount || debit.Category != "refund" ||
				(credit.Type != "refund_failure" && credit.Category != "refund_failure") {
				valid = false
				continue
			}
			seenBalances[debit.ID], seenBalances[credit.ID] = true, true
			pending = pending || debit.Status == "pending" || credit.Status == "pending"
			valid = valid && (debit.Status == "pending" || debit.Status == "available") && (credit.Status == "pending" || credit.Status == "available")
		case "succeeded":
			row, exists := expected[refund.ID]
			balance := refund.Balance
			if !exists || refund.FailureBalance != nil || balance == nil || balance.ID == "" || seenBalances[balance.ID] || balance.Source != refund.ID ||
				row.Amount != refund.Amount || balance.Amount != -refund.Amount || balance.Currency != charge.Currency ||
				(row.Release && balance.Category != "partial_capture_reversal") || (!row.Release && balance.Category != "refund") {
				valid = false
				continue
			}
			delete(expected, refund.ID)
			seenBalances[balance.ID] = true
			pending = pending || balance.Status == "pending"
			valid = valid && (balance.Status == "pending" || balance.Status == "available")
		default:
			valid = false
		}
	}
	if !valid || len(expected) > 0 {
		observation.QuiescenceStatus, observation.QuiescenceReason = "conflict", "provider_balance_postings_do_not_match"
	} else if pending {
		observation.QuiescenceStatus, observation.QuiescenceReason = "pending", "provider_settlement_pending"
	} else {
		local, err := (&DB{DB: tx}).ObservePurchaseQuiescence(ctx, attempt.PurchaseID)
		if err != nil {
			return err
		}
		if !local.Satisfied() {
			observation.QuiescenceStatus, observation.QuiescenceReason = "pending", "merchant_work_not_quiescent"
		} else {
			observation.QuiescenceStatus, observation.QuiescenceReason = "verified", "available_provider_balances_and_quiescent_order_match"
		}
	}
	return nil
}
