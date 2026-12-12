package db

import (
	"context"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"intentguard.ai/internal/provider"
	"intentguard.ai/internal/provider/stripe"
)

type sandboxAppealProvider interface {
	disputeEvidenceProvider
	SubmitSandboxAppeal(context.Context, string, string, string) (string, error)
}

// SubmitSandboxAppeal sends one fixed test-stage operation after independently
// binding the current Stripe dispute to a captured and signed local fixture.
func (d *DB) SubmitSandboxAppeal(ctx context.Context, api sandboxAppealProvider, purchase, dispute, stage string) (string, error) {
	status, fields := stripe.SandboxAppealFields(stage)
	if id, err := uuid.Parse(purchase); err != nil || id.String() != purchase || fields == nil {
		return "", ErrQuoteMismatch
	}
	var binding struct{ Payment, Charge, Account string }
	bound := d.WithContext(ctx).Raw(`SELECT c.payment_id AS payment,c.charge_id AS charge,q.stripe_account_id AS account
		FROM managed_sandbox_card_fixtures f JOIN approved_quotes q USING(purchase_id)
		JOIN verified_fulfillment_capture_evidence c USING(purchase_id)
		JOIN payment_attempts a ON a.purchase_id=q.purchase_id AND a.provider_payment_id=c.payment_id
		JOIN stripe_disputes s ON s.payment_attempt_id=a.id AND s.charge_id=c.charge_id
		WHERE q.purchase_id=? AND f.fixture='appeal' AND s.dispute_id=? AND s.status=? AND s.amount_minor=1500
		AND q.amount_minor=1500 AND c.amount_minor=1500 AND q.currency='usd' AND a.state='succeeded'
		AND (?='initial' OR EXISTS(SELECT 1 FROM managed_sandbox_appeal_gates g
			WHERE g.purchase_id=q.purchase_id AND g.dispute_id=s.dispute_id AND g.stage='initial'))`, purchase, dispute, status, stage).Scan(&binding)
	if bound.Error != nil {
		return "", bound.Error
	}
	if bound.RowsAffected != 1 {
		return "", ErrQuoteMismatch
	}
	account, err := api.AuthenticatedAccount(ctx)
	if err != nil {
		return "", err
	}
	if account != binding.Account {
		return "", ErrQuoteMismatch
	}
	observed, err := api.RetrieveDispute(ctx, dispute)
	if err != nil {
		return "", err
	}
	if observed.ID != dispute || observed.Status != status || observed.ChargeID != binding.Charge || observed.PaymentID != binding.Payment ||
		observed.Currency != "usd" || observed.AmountMinor != 1500 || observed.EvidenceDueAt.IsZero() {
		return "", ErrQuoteMismatch
	}
	var active bool
	if err := d.WithContext(ctx).Raw("SELECT clock_timestamp() < CAST(? AS timestamptz)", observed.EvidenceDueAt).Scan(&active).Error; err != nil {
		return "", err
	}
	if !active {
		return "", ErrQuoteMismatch
	}
	ctx, cancel := context.WithDeadline(ctx, observed.EvidenceDueAt)
	defer cancel()
	key := "intentguard-appeal-" + stage + "-" + purchase
	ctx = provider.WithMutationRequestGate(ctx, func(actual provider.MutationRequest) error {
		digest, err := checkStripeMutation(actual, "https://api.stripe.com/v1/disputes/"+dispute, key, fields)
		if err != nil {
			return err
		}
		return d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL synchronous_commit=on").Error; err != nil {
				return err
			}
			created := tx.Exec(`INSERT INTO managed_sandbox_appeal_gates(purchase_id,dispute_id,stage,request_key,request_sha256)
				SELECT ?,s.dispute_id,?,?,? FROM stripe_disputes s JOIN payment_attempts a ON a.id=s.payment_attempt_id
				WHERE s.dispute_id=? AND s.status=? AND a.purchase_id=? AND a.provider_payment_id=?
				AND clock_timestamp() < CAST(? AS timestamptz)
				ON CONFLICT DO NOTHING`, purchase, stage, key, digest[:], dispute, status, purchase, binding.Payment, observed.EvidenceDueAt)
			if created.Error != nil {
				return created.Error
			}
			if created.RowsAffected != 1 {
				return ErrPaymentOutcomeUnknown
			}
			return nil
		})
	})
	return api.SubmitSandboxAppeal(ctx, dispute, key, stage)
}
