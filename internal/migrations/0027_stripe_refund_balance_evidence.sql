ALTER TABLE inbox ADD COLUMN classification_retry_at TIMESTAMPTZ;

CREATE TABLE stripe_refund_balance_evidence (
  refund_id TEXT PRIMARY KEY,
  payment_attempt_id UUID NOT NULL REFERENCES payment_attempts(id),
  provider_event_id UUID NOT NULL REFERENCES provider_events(id),
  balance_transaction_id TEXT NOT NULL UNIQUE,
  category TEXT NOT NULL CHECK (category IN ('refund','partial_capture_reversal')),
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
  observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER stripe_refund_balance_evidence_immutable BEFORE UPDATE OR DELETE ON stripe_refund_balance_evidence
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
REVOKE ALL ON stripe_refund_balance_evidence FROM PUBLIC;
