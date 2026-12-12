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

## Audit custody and credential rotation

`agenttrust audit export --session <uuid>` exports the two verified audit streams from one read-only PostgreSQL snapshot. Set `INTENTGUARD_AGENTTRUST_DB_DSN` and authenticate with a scoped auditor credential. On an independently controlled machine, generate a key with `agenttrust audit keygen --private-key-file <path>`, then seal that export with `agenttrust audit seal --evidence <file> --private-key-file <path>`. Retain the signed checkpoint and trusted public key independently of the application database. `agenttrust audit verify --evidence <new-export> --checkpoint <signed-file> --public-key <hex>` checks both anchored heads. The verifier accepts valid appends and rejects altered or truncated anchored history.

The database owner can run `agenttrust credential rotate --scope <uuid> --principal <uuid>` with `PAYPROOF_NEW_DEVELOPER_TOKEN` set locally to a new random credential. Rotation preserves the principal's scope, identity, permissions, and relations. Retired credentials cannot be reissued. `agenttrust credential revoke` disables the principal's credential using the same scope and principal flags. Requests authenticated before a rotation can finish under the existing operation gates.

## Stripe test-mode acceptance

The opt-in `TestPayProofStripeSandboxAcceptance` exercises a grant-bound create, confirm, capture and bounded full refund through Stripe, the Stripe CLI listener, and disposable PostgreSQL. Use `PAYPROOF_STRIPE_SANDBOX_ACCEPTANCE=1` only for an authorized sandbox run. Configure `PAYPROOF_STRIPE_ACCEPTANCE_KEY`, `PAYPROOF_STRIPE_ACCEPTANCE_WEBHOOK_SECRET`, and the disposable PostgreSQL runner locally. An optional `PAYPROOF_STRIPE_AVAILABLE_BALANCE=1` selects Stripe's available-balance test card and requires verified capture settlement. Keep the output and any `PAYPROOF_STRIPE_ACCEPTANCE_EVIDENCE` file private. The regular CI workflow skips this provider test.

The ordinary test card produced a matched capture and full refund with pending balances. The available-balance card verified capture settlement; the full refund matched the ledger while its balance transaction remained pending. Paid Claude verification, a real machine-payment harness, and cross-repository fault evaluation require separate evidence.
