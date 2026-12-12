package config

import (
	"testing"
)

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server.Port == "" {
		t.Error("expected default port")
	}
	if cfg.Stripe.APIVersion == "" {
		t.Error("expected default API version")
	}
	if cfg.Database.DSN == "" {
		t.Error("expected default DSN")
	}
	if !cfg.Security.TestModeOnly {
		t.Error("expected test mode only by default")
	}
}

func TestLiveKeyRejected(t *testing.T) {
	// Set a live-mode key via env and expect rejection
	// This is tested indirectly through Load; here we just verify the check function
	if isTestKey("sk_live_123") {
		t.Error("live key should not be treated as test key")
	}
	if !isTestKey("sk_test_123") {
		t.Error("test key should be treated as test key")
	}
	if isTestKey("pk_test_123") {
		t.Error("publishable key should not be treated as test secret key")
	}
}

func TestFromEnv(t *testing.T) {
	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
}
