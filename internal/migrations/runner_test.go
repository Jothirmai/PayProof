package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestCleanInstallAndMigrationIntegrityPostgres(t *testing.T) {
	if os.Getenv("INTENTGUARD_QUEUE_TEST") != "1" || os.Getenv("INTENTGUARD_DB_DSN") == "" {
		t.Skip("requires isolated native PostgreSQL integration database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	config, err := pgx.ParseConfig(os.Getenv("INTENTGUARD_DB_DSN"))
	if err != nil {
		t.Fatal("invalid test database configuration")
	}
	admin := stdlib.OpenDB(*config)
	defer admin.Close()
	schema := pgx.Identifier{"ig_migration_" + strings.ReplaceAll(uuid.NewString(), "-", "")}.Sanitize()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if _, err := admin.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	config.RuntimeParams["search_path"] = schema
	database := stdlib.OpenDB(*config)
	defer database.Close()
	var existing int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema=current_schema()`).Scan(&existing); err != nil || existing != 0 {
		t.Fatalf("fixture must start empty: tables=%d err=%v", existing, err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- Apply(ctx, database) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	entries, err := scripts.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		body, err := scripts.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		var digest string
		if err := database.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE name=$1", name).Scan(&digest); err != nil || digest != fmt.Sprintf("%x", sha256.Sum256(body)) {
			t.Fatalf("migration %s integrity: %v", name, err)
		}
	}
	var count, batches int
	if err := database.QueryRowContext(ctx, "SELECT count(*),count(DISTINCT applied_at) FROM schema_migrations").Scan(&count, &batches); err != nil || count != len(entries) || batches != 1 {
		t.Fatalf("concurrent installers did not commit exactly one batch: migrations=%d batches=%d err=%v", count, batches, err)
	}
	first, last := entries[0].Name(), entries[len(entries)-1].Name()
	if _, err := database.ExecContext(ctx, "UPDATE schema_migrations SET checksum='changed' WHERE name=$1", last); err != nil {
		t.Fatal(err)
	}
	// A missing early migration would be re-recorded before the later mismatch.
	// Its continued absence proves the failed run rolled back its work.
	if _, err := database.ExecContext(ctx, "DELETE FROM schema_migrations WHERE name=$1", first); err != nil {
		t.Fatal(err)
	}
	if err := Apply(ctx, database); err == nil || !strings.Contains(err.Error(), "migration checksum mismatch: "+last) {
		t.Fatalf("expected a checksum mismatch for %s: %v", last, err)
	}
	var checksum string
	if err := database.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE name=$1", first).Scan(&checksum); err != sql.ErrNoRows {
		t.Fatalf("failed migration run retained a partial journal entry: %v", err)
	}
	t.Logf("fresh install verified %d migration checksums and atomic rejection of drift", count)
}
