package agent

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"intentguard.ai/internal/auth"
)

type PaymentBudget struct {
	Currency     string `json:"currency"`
	MaximumMinor int64  `json:"maximum_minor"`
}

func (store Sessions) GrantPaymentBudget(ctx context.Context, p auth.Principal, session uuid.UUID, budget PaymentBudget) (PaymentBudget, error) {
	if p.Role != auth.Approver {
		return PaymentBudget{}, ErrForbidden
	}
	if budget.MaximumMinor < 1 || !currencyCode.MatchString(budget.Currency) {
		return PaymentBudget{}, ErrPaymentInput
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return PaymentBudget{}, err
	}
	defer tx.Rollback()
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT terminal_state IS NULL AND expires_at>clock_timestamp()
		FROM at_sessions WHERE scope_id=$1 AND id=$2 FOR UPDATE`, p.Scope, session).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return PaymentBudget{}, ErrNotFound
	}
	if err != nil {
		return PaymentBudget{}, err
	}
	if !active {
		return PaymentBudget{}, ErrConflict
	}
	var reviewer bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM at_principals WHERE scope_id=$1 AND id=$2
		AND role='approver' AND disabled_at IS NULL)`, p.Scope, p.ID).Scan(&reviewer); err != nil {
		return PaymentBudget{}, err
	}
	if !reviewer {
		return PaymentBudget{}, ErrForbidden
	}
	var fits bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(sum(reserved_minor),0)<=$3 AND COALESCE(bool_and(currency=$4),true)
		FROM at_reservation_status WHERE scope_id=$1 AND session_id=$2 AND state IN ('reserved','consumed')`,
		p.Scope, session, budget.MaximumMinor, budget.Currency).Scan(&fits)
	if err != nil {
		return PaymentBudget{}, err
	}
	if !fits {
		return PaymentBudget{}, ErrConflict
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO at_session_payment_budgets(scope_id,session_id,approver_id,currency,maximum_minor)
		VALUES ($1,$2,$3,$4,$5) ON CONFLICT(scope_id,session_id) DO NOTHING`, p.Scope, session, p.ID, budget.Currency, budget.MaximumMinor)
	if err != nil {
		return PaymentBudget{}, err
	}
	var stored PaymentBudget
	if err := tx.QueryRowContext(ctx, `SELECT currency,maximum_minor FROM at_session_payment_budgets
		WHERE scope_id=$1 AND session_id=$2`, p.Scope, session).Scan(&stored.Currency, &stored.MaximumMinor); err != nil {
		return PaymentBudget{}, err
	}
	if stored != budget {
		return PaymentBudget{}, ErrConflict
	}
	return stored, tx.Commit()
}
