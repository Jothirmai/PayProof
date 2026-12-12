CREATE TABLE inventory_cancellation_observations (
    id UUID PRIMARY KEY,
    attempt_id UUID NOT NULL UNIQUE REFERENCES payment_attempts(id),
    stripe_account_id TEXT NOT NULL CHECK (stripe_account_id<>''),
    payment_id TEXT NOT NULL CHECK (payment_id<>''),
    currency CHAR(3) NOT NULL,
    authorized_minor BIGINT NOT NULL CHECK (authorized_minor>0),
    observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER inventory_cancellation_observation_immutable BEFORE UPDATE OR DELETE ON inventory_cancellation_observations
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON inventory_cancellation_observations FROM PUBLIC;
