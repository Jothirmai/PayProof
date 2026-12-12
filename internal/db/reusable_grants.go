package db

import (
	"context"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type ReusableGrant struct {
	ID           string    `json:"id"`
	MerchantID   string    `json:"merchant_id"`
	Currency     string    `json:"currency"`
	CeilingMinor int64     `json:"ceiling_minor"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// IssueReusableGrant is an operator operation for explicitly reusable budgets.
// Individual child quotes still require their own single-use intent claims.
func (d *DB) IssueReusableGrant(ctx context.Context, grant ReusableGrant) error {
	if _, err := uuid.Parse(grant.ID); err != nil || grant.CeilingMinor <= 0 {
		return ErrQuoteMismatch
	}
	insert := d.WithContext(ctx).Exec(`INSERT INTO reusable_payment_grants
		(id,merchant_id,stripe_account_id,currency,ceiling_minor,expires_at)
		SELECT ?,merchant_id,stripe_account_id,?,?,? FROM trusted_merchants WHERE merchant_id=?
		AND CAST(? AS timestamptz)>clock_timestamp() AND EXISTS (SELECT 1 FROM pg_class
		WHERE oid='reusable_payment_grants'::regclass AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user))`,
		grant.ID, grant.Currency, grant.CeilingMinor, grant.ExpiresAt, grant.MerchantID, grant.ExpiresAt)
	if insert.Error != nil {
		return insert.Error
	}
	if insert.RowsAffected != 1 {
		return ErrQuoteMismatch
	}
	return nil
}

func reserveReusableGrant(tx *gorm.DB, grantID string, q ApprovedQuote) error {
	if _, err := uuid.Parse(grantID); err != nil {
		return ErrQuoteMismatch
	}
	reserved := tx.Exec(`UPDATE reusable_payment_grants SET reserved_minor=reserved_minor+?
		WHERE id=? AND merchant_id=? AND stripe_account_id=? AND currency=? AND expires_at>=? AND expires_at>clock_timestamp()
		AND ceiling_minor-committed_minor-reserved_minor>=?`, q.AmountMinor, grantID, q.MerchantID, q.StripeAccountID, q.Currency, q.ExpiresAt, q.AmountMinor)
	if reserved.Error != nil {
		return reserved.Error
	}
	if reserved.RowsAffected != 1 {
		return ErrQuoteMismatch
	}
	return tx.Exec(`INSERT INTO reusable_grant_allocations(purchase_id,grant_id,approved_minor) VALUES (?,?,?)`, q.PurchaseID, grantID, q.AmountMinor).Error
}

func settleReusableGrant(tx *gorm.DB, purchase string, captured int64) error {
	// The worker already holds the purchase lock. Returning an allocation
	// only on its first settlement makes the budget update replay-safe.
	var row struct {
		GrantID       string
		ApprovedMinor int64
	}
	settled := tx.Raw(`UPDATE reusable_grant_allocations SET captured_minor=?
		WHERE purchase_id=? AND captured_minor IS NULL RETURNING grant_id,approved_minor`, captured, purchase).Scan(&row)
	if settled.Error != nil || settled.RowsAffected == 0 {
		return settled.Error
	}
	updated := tx.Exec(`UPDATE reusable_payment_grants SET reserved_minor=reserved_minor-?,committed_minor=committed_minor+?
		WHERE id=?`, row.ApprovedMinor, captured, row.GrantID)
	return updated.Error
}
