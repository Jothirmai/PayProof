# IntentGuard AI — Makefile
# Build, test, lint, and local development commands.

.PHONY: bootstrap lint test race integration stripe-smoke explore regression agent-smoke reconcile-fixtures report clean migrate-up migrate-down proto tidy vet fmt

# Variables
GO ?= go
DOCKER_COMPOSE ?= docker compose
MIGRATIONS_DIR := internal/migrations
POSTGRES_DSN ?= host=127.0.0.1 port=5433 user=intentguard dbname=intentguard_test sslmode=disable

bootstrap: ## Start local services (Postgres + stripe-mock) and run migrations
	$(DOCKER_COMPOSE) up -d
	$(MAKE) migrate-up

migrate-up: ## Apply database migrations
	INTENTGUARD_DB_DSN="$(POSTGRES_DSN)" $(GO) run ./cmd/migrate

migrate-down: ## Rollback (manual; inspect migrations first)
	@echo "Manual rollback required. Review internal/migrations/"

lint: ## Run Go linters
	$(GO) fmt ./...
	$(GO) vet ./...
	@if command -v staticcheck >/dev/null 2>&1; then staticcheck ./...; fi

fmt: ## Format Go code
	$(GO) fmt ./...

vet: ## Run go vet
	$(GO) vet ./...

tidy: ## Tidy modules
	$(GO) mod tidy

test: ## Run unit tests
	$(GO) test ./...

race: ## Run tests with race detector
	$(GO) test -race ./...

integration: ## Run database integration tests (local Postgres required)
	INTENTGUARD_QUEUE_TEST=1 INTENTGUARD_DB_DSN="$(POSTGRES_DSN)" $(GO) test -count=1 -run Postgres ./internal/db ./internal/httpapi

stripe-smoke: ## Gated Stripe TEST-mode smoke test (requires STRIPE_TEST_SECRET_KEY)
	@if [ -z "$$STRIPE_TEST_SECRET_KEY" ]; then echo "Set STRIPE_TEST_SECRET_KEY"; exit 1; fi
	INTENTGUARD_STRIPE_SMOKE=1 $(GO) test -count=1 -run TestSandboxPaymentIntentSmoke ./internal/provider/stripe

explore: ## Run deterministic fault-schedule exploration
	$(GO) run ./cmd/intentguard explore --scenario concurrent-fulfillment --seed 42 --max-schedules 1000

regression: ## Replay generated counterexamples and run generated regression tests
	$(GO) test ./tests/contract/...
	$(GO) test ./internal/scheduler

agent-smoke: ## Run mocked Anthropic transport and token-reservation smoke test
	$(GO) test -count=1 -run TestClaudeClientCorrelatesToolsAndReservesCost ./internal/agent

reconcile-fixtures: ## Run REC-01..10 reconciliation fixtures
	$(GO) test ./internal/reconcile

report: ## Generate JSON, HTML, and SARIF reports
	mkdir -p reports
	$(GO) run ./cmd/intentguard explore --seed 42 --report-out reports/run.json
	$(GO) run ./cmd/intentguard report --input reports/run.json --format html --out reports/run.html
	$(GO) run ./cmd/intentguard report --input reports/run.json --format sarif --out reports/run.sarif

clean: ## Clean build artifacts
	$(GO) clean -cache
	rm -rf reports/ out/

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-20s\033[0m %s\n", $$1, $$2}'
