package config

import (
	"os"
	"time"

	"github.com/spf13/viper"
)

// Config holds runtime configuration for IntentGuard AI.
type Config struct {
	Database struct {
		DSN          string
		MaxOpenConns int
		MaxIdleConns int
		MaxLifetime  time.Duration
	}
	Server struct {
		Port         string
		ReadTimeout  time.Duration
		WriteTimeout time.Duration
	}
	Stripe struct {
		TestSecretKey string
		WebhookSecret string
		APIVersion    string
		BaseURL       string
	}
	Anthropic struct {
		APIKey     string
		MaxCostUSD float64
		MaxTokens  int
		Enabled    bool
	}
	Scheduler struct {
		MaxSchedules int
		Seed         int64
		FaultBudget  int
	}
	Security struct {
		TestModeOnly     bool
		AllowlistedHosts []string
		RedactSecrets    bool
	}
	LogLevel string
}

// Load reads configuration from environment variables and config files.
func Load() (*Config, error) {
	v := viper.New()
	v.SetEnvPrefix("INTENTGUARD")
	v.AutomaticEnv()

	v.SetDefault("database.dsn", "host=localhost port=5432 user=intentguard password=intentguard dbname=intentguard sslmode=disable")
	v.SetDefault("server.port", "8080")
	v.SetDefault("server.read_timeout", "10s")
	v.SetDefault("server.write_timeout", "10s")
	v.SetDefault("stripe.api_version", "2024-06-20")
	v.SetDefault("stripe.base_url", "https://api.stripe.com")
	v.SetDefault("anthropic.max_cost_usd", 20.0)
	v.SetDefault("anthropic.max_tokens", 4000)
	v.SetDefault("anthropic.enabled", false)
	v.SetDefault("scheduler.max_schedules", 500)
	v.SetDefault("scheduler.seed", 42)
	v.SetDefault("scheduler.fault_budget", 3)
	v.SetDefault("security.test_mode_only", true)
	v.SetDefault("security.redact_secrets", true)
	v.SetDefault("log_level", "info")

	cfg := &Config{}

	cfg.Database.DSN = v.GetString("database.dsn")
	cfg.Database.MaxOpenConns = v.GetInt("database.max_open_conns")
	cfg.Database.MaxIdleConns = v.GetInt("database.max_idle_conns")
	if cfg.Database.MaxOpenConns == 0 {
		cfg.Database.MaxOpenConns = 25
	}
	if cfg.Database.MaxIdleConns == 0 {
		cfg.Database.MaxIdleConns = 5
	}
	cfg.Database.MaxLifetime, _ = time.ParseDuration(v.GetString("database.max_lifetime"))

	cfg.Server.Port = v.GetString("server.port")
	cfg.Server.ReadTimeout, _ = time.ParseDuration(v.GetString("server.read_timeout"))
	cfg.Server.WriteTimeout, _ = time.ParseDuration(v.GetString("server.write_timeout"))

	cfg.Stripe.TestSecretKey = v.GetString("stripe.test_secret_key")
	cfg.Stripe.WebhookSecret = v.GetString("stripe.webhook_secret")
	cfg.Stripe.APIVersion = v.GetString("stripe.api_version")
	cfg.Stripe.BaseURL = v.GetString("stripe.base_url")

	cfg.Anthropic.APIKey = v.GetString("anthropic.api_key")
	cfg.Anthropic.MaxCostUSD = v.GetFloat64("anthropic.max_cost_usd")
	cfg.Anthropic.MaxTokens = v.GetInt("anthropic.max_tokens")
	cfg.Anthropic.Enabled = v.GetBool("anthropic.enabled")

	cfg.Scheduler.MaxSchedules = v.GetInt("scheduler.max_schedules")
	cfg.Scheduler.Seed = v.GetInt64("scheduler.seed")
	cfg.Scheduler.FaultBudget = v.GetInt("scheduler.fault_budget")

	cfg.Security.TestModeOnly = v.GetBool("security.test_mode_only")
	cfg.Security.RedactSecrets = v.GetBool("security.redact_secrets")
	cfg.Security.AllowlistedHosts = v.GetStringSlice("security.allowlisted_hosts")
	if len(cfg.Security.AllowlistedHosts) == 0 {
		cfg.Security.AllowlistedHosts = []string{"api.stripe.com", "localhost"}
	}
	cfg.LogLevel = v.GetString("log_level")

	if cfg.Security.TestModeOnly && cfg.Stripe.TestSecretKey != "" {
		if !isTestKey(cfg.Stripe.TestSecretKey) {
			return nil, ErrLiveKeyRejected
		}
	}

	return cfg, nil
}

// isTestKey rejects live-mode Stripe keys (ADR-007). Only sk_test_* keys are accepted.
func isTestKey(key string) bool {
	return len(key) >= 8 && key[:8] == "sk_test_"
}

// ErrLiveKeyRejected is returned when a live-mode Stripe key is detected.
var ErrLiveKeyRejected = &configError{msg: "live-mode Stripe credentials are rejected; test-mode keys only"}

type configError struct {
	msg string
}

func (e *configError) Error() string { return e.msg }

func (e *configError) Unwrap() error { return nil }

// FromEnv loads config purely from environment (used by CLI).
func FromEnv() (*Config, error) {
	cfg, err := Load()
	if err != nil {
		return nil, err
	}
	// Override from explicit env if set
	if dsn := os.Getenv("INTENTGUARD_DB_DSN"); dsn != "" {
		cfg.Database.DSN = dsn
	}
	return cfg, nil
}
