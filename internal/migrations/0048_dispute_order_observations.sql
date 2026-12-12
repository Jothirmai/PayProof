CREATE TABLE dispute_order_observations (
    provider_event_id UUID PRIMARY KEY REFERENCES provider_events(id),
    dispute_id TEXT NOT NULL REFERENCES stripe_disputes(dispute_id),
    provider_status TEXT NOT NULL,
    stripe_account_id TEXT NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER dispute_order_observation_immutable BEFORE UPDATE OR DELETE ON dispute_order_observations
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON dispute_order_observations FROM PUBLIC;
