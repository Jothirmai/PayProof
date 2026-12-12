# PayProof

PayProof is a Go/PostgreSQL project for merchant-side correctness in agent-initiated Stripe test-mode checkouts.

- **IntentGuard** explores bounded webhook and crash schedules and produces replayable counterexamples and Go regressions.
- **AgentTrust** binds structured proposals to human approval before sandbox execution and records a scoped audit.
- **AgentPay Reliability** reconciles approval, provider, merchant ledger, and independent delivery evidence.

## Run locally

Install Go 1.26 or later. Run the fixture dashboard without Stripe credentials or a database.

```sh
go run ./cmd/intentguard serve --port 8080
```

Open `http://127.0.0.1:8080/dashboard/`. The demo uses synthetic workspace rows and runs the actual bounded model and reconciliation evaluator.

```sh
go test ./...
go run ./cmd/intentguard explore --scenario duplicate-fulfillment --seed 42
go run ./cmd/intentguard evaluate --seed 42 --control-trials 1000
go run ./cmd/intentguard reconcile --evidence fixtures/reconciliation_demo.json
```

For scoped workflows, configure PostgreSQL, run `go run ./cmd/migrate`, and set `INTENTGUARD_AGENTTRUST_DB_DSN` before starting the local API. The database integration suite is available through `make integration` or `scripts/test-native-postgres.ps1`.

The project uses local simulations, signed synthetic fixtures, and intercepted provider transport as distinct forms of evidence. Authentic scoped settlement, independent external evaluation, and production operations have separate acceptance requirements.
