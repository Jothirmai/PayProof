CREATE TABLE quote_approval_claims (
  intent_id UUID PRIMARY KEY REFERENCES intents(id),
  purchase_id UUID NOT NULL UNIQUE REFERENCES approved_quotes(purchase_id)
);
INSERT INTO quote_approval_claims (intent_id,purchase_id)
SELECT p.intent_id,q.purchase_id FROM approved_quotes q JOIN purchases p ON p.id=q.purchase_id;
CREATE TRIGGER quote_approval_claims_immutable BEFORE UPDATE OR DELETE ON quote_approval_claims
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

CREATE TABLE compensation_jobs (
  effect_key TEXT PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','completed','failed')),
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE reference_external_entitlements (
  purchase_id UUID PRIMARY KEY REFERENCES purchases(id),
  reversed_at TIMESTAMPTZ
);
CREATE TABLE reference_compensation_inbox (
  effect_key TEXT PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE provider_events ADD COLUMN stripe_charge_id TEXT;
ALTER TABLE payment_attempts ADD COLUMN stripe_charge_id TEXT;
CREATE TABLE stripe_disputes (
  dispute_id TEXT PRIMARY KEY,
  payment_attempt_id UUID NOT NULL REFERENCES payment_attempts(id),
  charge_id TEXT NOT NULL,
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
  currency CHAR(3) NOT NULL,
  status TEXT NOT NULL,
  occurred_at TIMESTAMPTZ NOT NULL
);
CREATE VIEW active_local_entitlements AS
SELECT e.* FROM local_entitlements e
WHERE e.reversed_at IS NULL AND NOT EXISTS (
  SELECT 1 FROM stripe_disputes d JOIN payment_attempts a ON a.id=d.payment_attempt_id
  WHERE a.purchase_id=e.purchase_id AND d.status NOT IN ('won','warning_closed','prevented')
);
REVOKE ALL ON quote_approval_claims,compensation_jobs,reference_external_entitlements,reference_compensation_inbox,stripe_disputes,active_local_entitlements FROM PUBLIC;
ALTER TABLE provider_events ADD COLUMN stripe_occurred_at TIMESTAMPTZ;
