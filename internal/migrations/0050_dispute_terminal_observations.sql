CREATE TABLE dispute_terminal_observations (
    provider_event_id UUID NOT NULL REFERENCES provider_events(id),
    dispute_id TEXT NOT NULL,
    provider_status TEXT NOT NULL,
    stripe_account_id TEXT NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (provider_event_id,provider_status)
);
CREATE TRIGGER dispute_terminal_observation_immutable BEFORE UPDATE OR DELETE ON dispute_terminal_observations
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON dispute_terminal_observations FROM PUBLIC;
