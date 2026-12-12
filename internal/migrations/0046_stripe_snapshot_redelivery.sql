ALTER TABLE provider_events ADD COLUMN stripe_snapshot_digest BYTEA
  CHECK (stripe_snapshot_digest IS NULL OR octet_length(stripe_snapshot_digest)=32);

CREATE TABLE stripe_equivalent_deliveries (
    provider_event_id UUID NOT NULL REFERENCES provider_events(id),
    received_digest BYTEA NOT NULL CHECK (octet_length(received_digest)=32),
    first_seen TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (provider_event_id,received_digest)
);
CREATE TRIGGER stripe_equivalent_deliveries_immutable BEFORE UPDATE OR DELETE ON stripe_equivalent_deliveries
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON stripe_equivalent_deliveries FROM PUBLIC;
