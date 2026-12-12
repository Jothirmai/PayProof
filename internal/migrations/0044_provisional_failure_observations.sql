CREATE TABLE provisional_failure_observations (
    provider_event_id UUID PRIMARY KEY REFERENCES provider_events(id),
    purchase_id UUID NOT NULL REFERENCES approved_quotes(purchase_id),
    payment_id TEXT NOT NULL,
    stripe_account_id TEXT NOT NULL,
    provider_status TEXT NOT NULL,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER provisional_failure_observations_immutable BEFORE UPDATE OR DELETE ON provisional_failure_observations
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON provisional_failure_observations FROM PUBLIC;
