CREATE TABLE stripe_dispute_balance_entries (
  balance_id TEXT PRIMARY KEY,
  dispute_id TEXT NOT NULL REFERENCES stripe_disputes(dispute_id),
  source_ref TEXT NOT NULL,
  currency CHAR(3) NOT NULL,
  amount_minor BIGINT NOT NULL,
  fee_minor BIGINT NOT NULL,
  net_minor BIGINT NOT NULL,
  category TEXT NOT NULL,
  CHECK (amount_minor::numeric-fee_minor=net_minor::numeric)
);
CREATE TABLE stripe_dispute_observations (
  id UUID PRIMARY KEY,
  dispute_id TEXT NOT NULL REFERENCES stripe_disputes(dispute_id),
  observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  provider_status TEXT,
  status TEXT NOT NULL CHECK (status IN ('observed','unresolved','needs_review')),
  reason TEXT NOT NULL,
  balance_count INTEGER NOT NULL CHECK (balance_count>=0)
);
CREATE TRIGGER stripe_dispute_balance_entries_immutable BEFORE UPDATE OR DELETE ON stripe_dispute_balance_entries
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
REVOKE ALL ON stripe_dispute_balance_entries,stripe_dispute_observations FROM PUBLIC;
CREATE VIEW stripe_dispute_financial_exposure AS
SELECT dispute_id,currency,sum(amount_minor) AS gross_movement_minor,
       sum(fee_minor) AS fees_minor,sum(net_minor) AS net_movement_minor
FROM stripe_dispute_balance_entries GROUP BY dispute_id,currency;
REVOKE ALL ON stripe_dispute_financial_exposure FROM PUBLIC;
