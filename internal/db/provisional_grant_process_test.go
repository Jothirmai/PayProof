package db

import (
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

	"intentguard.ai/internal/config"
	"intentguard.ai/internal/provider"
)

type provisionalEvidenceFixture struct {
	account string
	payment provider.PaymentSnapshot
}

func (f provisionalEvidenceFixture) AuthenticatedAccount(context.Context) (string, error) {
	return f.account, nil
}
func (f provisionalEvidenceFixture) RetrievePayment(context.Context, string) (provider.PaymentSnapshot, error) {
	return f.payment, nil
}

func runProvisionalGrantChild(t *testing.T, ctx context.Context, d *DB, purchase string) {
	t.Helper()
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := d.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil || !strings.HasPrefix(schema, "ig_dbtest_") {
		t.Fatal("isolated PostgreSQL schema required")
	}
	dsn := cfg.Database.DSN
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("invalid test database URL")
		}
		query := parsed.Query()
		query.Set("search_path", schema)
		parsed.RawQuery = query.Encode()
		dsn = parsed.String()
	} else {
		dsn += " search_path=" + schema
	}
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProvisionalGrantChild$")
	child.Env = append(os.Environ(), "INTENTGUARD_DB_DSN="+dsn, "IG_PROVISIONAL_CHILD_PURCHASE="+purchase)
	var stopped *exec.ExitError
	if err := child.Run(); !errors.As(err, &stopped) || stopped.ExitCode() != 42 {
		t.Fatalf("provisional grant child missed commit boundary: %v", err)
	}
	t.Logf("provisional authorization and entitlement committed before child exit=%d", stopped.ExitCode())
}

func TestProvisionalGrantChild(t *testing.T) {
	purchase := os.Getenv("IG_PROVISIONAL_CHILD_PURCHASE")
	if purchase == "" {
		t.Skip("subprocess fixture")
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(cfg)
	if err != nil {
		t.Fatal("could not open isolated test database")
	}
	defer d.Close()
	var schema string
	if err := d.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil || !strings.HasPrefix(schema, "ig_dbtest_") {
		t.Fatal("isolated PostgreSQL schema required")
	}
	var binding struct {
		Account, PaymentID, Currency string
		AmountMinor                  int64
	}
	if r := d.Raw(`SELECT q.stripe_account_id AS account,q.currency,q.amount_minor,a.provider_payment_id AS payment_id
		FROM approved_quotes q JOIN payment_attempts a USING(purchase_id) WHERE q.purchase_id=?`, purchase).Scan(&binding); r.Error != nil || r.RowsAffected != 1 {
		t.Fatal("missing provisional process fixture")
	}
	api := provisionalEvidenceFixture{account: binding.Account, payment: provider.PaymentSnapshot{
		ProviderID: binding.PaymentID, AmountMinor: binding.AmountMinor, Currency: binding.Currency, Status: "requires_capture", CaptureMethod: "manual"}}
	err = d.grantReferenceProvisional(context.Background(), api, purchase, func() { os.Exit(42) })
	t.Fatalf("provisional grant did not commit: %v", err)
}
