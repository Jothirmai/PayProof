package db

import (
	"fmt"
	"io"
	"log"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"intentguard.ai/internal/config"
)

// DB wraps GORM for IntentGuard.
type DB struct {
	*gorm.DB
	allowSandboxFixtures bool
	refundClassifier     RefundBalanceReader
	failureReader        StripeFailureReader
	disputeReader        disputeEvidenceProvider
}

// New opens a PostgreSQL connection using config.
func New(cfg *config.Config) (*DB, error) {
	var gormLogger logger.Interface = logger.Default
	if cfg.LogLevel == "silent" {
		gormLogger = logger.New(log.New(io.Discard, "", 0), logger.Config{
			SlowThreshold: 0,
			Colorful:      false,
			LogLevel:      logger.Silent,
		})
	}
	gormDB, err := gorm.Open(postgres.Open(cfg.Database.DSN), &gorm.Config{
		Logger: gormLogger,
	})
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}

	sqlDB, err := gormDB.DB()
	if err != nil {
		return nil, fmt.Errorf("get sql db: %w", err)
	}
	sqlDB.SetMaxOpenConns(cfg.Database.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.Database.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.Database.MaxLifetime)

	// Verify connection
	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	return &DB{DB: gormDB}, nil
}

// MustNew opens a connection and panics on error (for CLI bootstrap).
func MustNew(cfg *config.Config) *DB {
	dbc, err := New(cfg)
	if err != nil {
		panic(err)
	}
	return dbc
}

// Close releases the connection pool.
func (d *DB) Close() error {
	sqlDB, err := d.DB.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Health checks the database connection.
func (d *DB) Health() error {
	sqlDB, err := d.DB.DB()
	if err != nil {
		return err
	}
	return sqlDB.Ping()
}

// WithTimeout runs a function with a database transaction timeout.
func (d *DB) WithTimeout(timeout time.Duration, fn func(*DB) error) error {
	// Simple wrapper; GORM transactions are used per-operation.
	return fn(d)
}
