-- Migration 0001_core.sql
-- IntentGuard AI core schema (Part III, B3)
-- Amounts use BIGINT minor units; currency is ISO 4217 lowercase text.
-- Never use floating-point money.

CREATE TABLE IF NOT EXISTS intents (
  id UUID PRIMARY KEY,
  agent_id TEXT NOT NULL,
  merchant_id TEXT NOT NULL,
  currency CHAR(3) NOT NULL,
  max_total_minor BIGINT NOT NULL CHECK(max_total_minor>=0),
  cart_digest BYTEA NOT NULL,
  status TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS approvals (
  id UUID PRIMARY KEY,
  intent_id UUID NOT NULL REFERENCES intents(id),
  nonce_digest BYTEA NOT NULL UNIQUE,
  status TEXT NOT NULL,
  granted_at TIMESTAMPTZ NOT NULL,
  consumed_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  UNIQUE(intent_id, id)
);

CREATE TABLE IF NOT EXISTS budgets (
  intent_id UUID PRIMARY KEY REFERENCES intents(id),
  reserved_minor BIGINT NOT NULL DEFAULT 0 CHECK(reserved_minor>=0),
  committed_minor BIGINT NOT NULL DEFAULT 0 CHECK(committed_minor>=0)
);

CREATE TABLE IF NOT EXISTS purchases (
  id UUID PRIMARY KEY,
  intent_id UUID NOT NULL REFERENCES intents(id),
  merchant_order_ref TEXT NOT NULL,
  state TEXT NOT NULL,
  UNIQUE(intent_id, merchant_order_ref)
);

CREATE TABLE IF NOT EXISTS payment_attempts (
  id UUID PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  provider TEXT NOT NULL,
  provider_payment_id TEXT,
  idempotency_key TEXT NOT NULL,
  amount_minor BIGINT NOT NULL,
  currency CHAR(3) NOT NULL,
  state TEXT NOT NULL,
  UNIQUE(provider, idempotency_key)
);

CREATE TABLE IF NOT EXISTS provider_events (
  id UUID PRIMARY KEY,
  provider TEXT NOT NULL,
  provider_event_id TEXT NOT NULL,
  provider_payment_id TEXT,
  origin TEXT NOT NULL,
  verified_signature BOOLEAN NOT NULL,
  payload_digest BYTEA NOT NULL,
  received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE(provider, provider_event_id)
);

CREATE TABLE IF NOT EXISTS inbox (
  provider_event_id UUID PRIMARY KEY REFERENCES provider_events(id),
  processing_state TEXT NOT NULL,
  attempt_count INT NOT NULL DEFAULT 0,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS business_effects (
  id UUID PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  effect_type TEXT NOT NULL,
  effect_key TEXT NOT NULL,
  state TEXT NOT NULL,
  UNIQUE(purchase_id, effect_type, effect_key)
);

CREATE TABLE IF NOT EXISTS outbox (
  id UUID PRIMARY KEY,
  effect_id UUID NOT NULL REFERENCES business_effects(id),
  destination TEXT NOT NULL,
  payload_digest BYTEA NOT NULL,
  state TEXT NOT NULL,
  attempts INT NOT NULL DEFAULT 0,
  next_attempt_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS audit_events (
  id UUID PRIMARY KEY,
  run_id UUID NOT NULL,
  seq BIGINT NOT NULL,
  event_type TEXT NOT NULL,
  origin TEXT NOT NULL,
  actor TEXT NOT NULL,
  payload_digest BYTEA NOT NULL,
  previous_hash BYTEA,
  event_hash BYTEA NOT NULL,
  observed_at TIMESTAMPTZ NOT NULL,
  logical_tick BIGINT,
  UNIQUE(run_id, seq)
);

CREATE TABLE IF NOT EXISTS ledger_entries (
  id UUID PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  source TEXT NOT NULL,
  source_ref TEXT NOT NULL,
  entry_type TEXT NOT NULL,
  amount_minor BIGINT NOT NULL,
  currency CHAR(3) NOT NULL,
  effective_at TIMESTAMPTZ NOT NULL,
  UNIQUE(source, source_ref, entry_type)
);

CREATE TABLE IF NOT EXISTS deliveries (
  id UUID PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  delivery_key TEXT NOT NULL,
  status TEXT NOT NULL,
  units BIGINT NOT NULL,
  delivered_at TIMESTAMPTZ,
  UNIQUE(purchase_id, delivery_key)
);

CREATE TABLE IF NOT EXISTS verification_runs (
  id UUID PRIMARY KEY,
  scenario TEXT NOT NULL,
  seed BIGINT NOT NULL,
  scheduler_version TEXT NOT NULL,
  status TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS violations (
  id UUID PRIMARY KEY,
  run_id UUID NOT NULL REFERENCES verification_runs(id),
  invariant_id TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  artifact_path TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS reconciliation_findings (
  id UUID PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  rule_id TEXT NOT NULL,
  status TEXT NOT NULL,
  evidence JSONB NOT NULL
);

-- Migration 0002_indexes
CREATE INDEX IF NOT EXISTS idx_payment_attempts_purchase_id ON payment_attempts(purchase_id);
CREATE INDEX IF NOT EXISTS idx_provider_events_provider_payment_id ON provider_events(provider_payment_id);
CREATE INDEX IF NOT EXISTS idx_audit_events_run_id_seq ON audit_events(run_id, seq);
CREATE INDEX IF NOT EXISTS idx_ledger_entries_purchase_effective ON ledger_entries(purchase_id, effective_at);
CREATE INDEX IF NOT EXISTS idx_deliveries_purchase_id ON deliveries(purchase_id);
CREATE INDEX IF NOT EXISTS idx_outbox_state_next ON outbox(state, next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_reconciliation_findings_purchase_status ON reconciliation_findings(purchase_id, status);

-- Atomic approval + reservation transaction (application-side template; see B3)
-- BEGIN;
-- SELECT * FROM approvals WHERE id=$1 FOR UPDATE;
-- SELECT * FROM budgets WHERE intent_id=$2 FOR UPDATE;
-- UPDATE budgets SET reserved_minor=reserved_minor+$3 WHERE intent_id=$2;
-- COMMIT;
