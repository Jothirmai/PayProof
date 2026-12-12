package db

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"intentguard.ai/internal/policy"
)

// ReserveApproval holds an approved amount before any external payment call.
// A caller must keep the reservation while a provider outcome is unknown.
func (d *DB) ReserveApproval(ctx context.Context, p policy.ProposedPayment) (bool, error) {
	if _, err := uuid.Parse(p.IntentID); err != nil {
		return false, fmt.Errorf("invalid intent ID")
	}
	if _, err := uuid.Parse(p.ApprovalID); err != nil {
		return false, fmt.Errorf("invalid approval ID")
	}
	cart, err := hex.DecodeString(p.CartDigest)
	if err != nil || len(cart) != 32 || p.AmountMinor <= 0 ||
		p.AgentSessionID == "" || p.MerchantID == "" || p.Currency == "" ||
		p.RequestKey == "" || p.LogicalPurchaseID == "" {
		return false, fmt.Errorf("incomplete payment proposal")
	}
	reserved := false
	err = d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updated := tx.Exec(`
            UPDATE approvals AS a
            SET status = 'RESERVED'
            FROM intents AS i
            WHERE a.id = ? AND a.intent_id = i.id AND i.id = ?
              AND a.status = 'GRANTED' AND a.revoked_at IS NULL
              AND i.status = 'APPROVED' AND i.expires_at > clock_timestamp()
              AND i.agent_id = ? AND i.merchant_id = ? AND i.currency = ?
              AND i.cart_digest = ? AND i.max_total_minor >= ?
        `, p.ApprovalID, p.IntentID, p.AgentSessionID, p.MerchantID, p.Currency, cart, p.AmountMinor)
		if updated.Error != nil || updated.RowsAffected == 0 {
			return updated.Error
		}
		if err := tx.Exec("INSERT INTO budgets(intent_id) VALUES (?) ON CONFLICT DO NOTHING", p.IntentID).Error; err != nil {
			return err
		}
		updated = tx.Exec(`
            UPDATE budgets AS b SET reserved_minor = reserved_minor + ?
            FROM intents AS i
            WHERE b.intent_id = i.id AND i.id = ? AND i.expires_at > clock_timestamp()
              AND i.max_total_minor - b.committed_minor - b.reserved_minor >= ?
        `, p.AmountMinor, p.IntentID, p.AmountMinor)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected == 0 {
			return errBudgetDenied
		}
		if err := tx.Exec(`
            INSERT INTO approval_reservations (approval_id, request_key, logical_purchase_id, amount_minor)
            VALUES (?, ?, ?, ?)
        `, p.ApprovalID, p.RequestKey, p.LogicalPurchaseID, p.AmountMinor).Error; err != nil {
			return err
		}
		reserved = true
		return nil
	})
	if err == errBudgetDenied {
		return false, nil
	}
	return reserved && err == nil, err
}

var errBudgetDenied = fmt.Errorf("approval budget exceeded or expired")

// ConsumeApproval moves a confirmed reservation into committed spend. It is
// safe to retry with the same approval and request key after a commit.
func (d *DB) ConsumeApproval(ctx context.Context, approvalID, requestKey string) (bool, error) {
	consumed := false
	err := d.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var reservation struct {
			IntentID    string
			AmountMinor int64
			Status      string
		}
		row := tx.Raw(`
            SELECT a.intent_id, a.status, r.amount_minor
            FROM approvals a JOIN approval_reservations r ON r.approval_id = a.id
            WHERE a.id = ? AND r.request_key = ? FOR UPDATE OF a
        `, approvalID, requestKey).Scan(&reservation)
		if row.Error != nil || row.RowsAffected == 0 {
			return row.Error
		}
		if reservation.Status == "CONSUMED" {
			consumed = true
			return nil
		}
		if reservation.Status != "RESERVED" {
			return nil
		}
		update := tx.Exec(`
            UPDATE budgets SET reserved_minor = reserved_minor - ?, committed_minor = committed_minor + ?
            WHERE intent_id = ? AND reserved_minor >= ?
        `, reservation.AmountMinor, reservation.AmountMinor, reservation.IntentID, reservation.AmountMinor)
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != 1 {
			return fmt.Errorf("approval reservation budget is missing or inconsistent")
		}
		if err := tx.Exec("UPDATE approvals SET status = 'CONSUMED', consumed_at = clock_timestamp() WHERE id = ?", approvalID).Error; err != nil {
			return err
		}
		consumed = true
		return nil
	})
	return consumed && err == nil, err
}
