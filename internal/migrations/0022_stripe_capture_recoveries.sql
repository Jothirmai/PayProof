CREATE TABLE stripe_capture_recoveries (
  provider_event_id UUID PRIMARY KEY REFERENCES provider_events(id),
  purchase_id UUID NOT NULL UNIQUE REFERENCES purchases(id),
  payment_id TEXT NOT NULL UNIQUE,
  account_id TEXT NOT NULL,
  charge_id TEXT NOT NULL,
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
  currency TEXT NOT NULL,
  recovered_by NAME NOT NULL DEFAULT session_user,
  recovered_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER stripe_capture_recoveries_immutable BEFORE UPDATE OR DELETE ON stripe_capture_recoveries
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
REVOKE ALL ON stripe_capture_recoveries FROM PUBLIC;
