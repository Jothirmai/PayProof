CREATE TABLE managed_stripe_state_evidence (
    sequence BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    attempt_id UUID NOT NULL REFERENCES payment_attempts(id),
    previous_state TEXT,
    state TEXT NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE FUNCTION record_managed_stripe_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.provider<>'stripe' OR NOT EXISTS (SELECT 1 FROM approved_quotes WHERE purchase_id=NEW.purchase_id) THEN
        RETURN NEW;
    END IF;
    IF TG_OP='INSERT' THEN
        INSERT INTO managed_stripe_state_evidence(attempt_id,state) VALUES (NEW.id,NEW.state);
    ELSIF NEW.state IS DISTINCT FROM OLD.state THEN
        IF OLD.state IN ('succeeded','canceled') THEN
            RAISE EXCEPTION 'managed Stripe attempt terminal state cannot regress';
        END IF;
        IF NEW.state NOT IN ('pending','processing','payment_failed','succeeded','canceled') THEN
            RAISE EXCEPTION 'unknown managed Stripe attempt state';
        END IF;
        INSERT INTO managed_stripe_state_evidence(attempt_id,previous_state,state) VALUES (NEW.id,OLD.state,NEW.state);
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER managed_stripe_state_record AFTER INSERT OR UPDATE OF state ON payment_attempts
    FOR EACH ROW EXECUTE FUNCTION record_managed_stripe_state();
CREATE TRIGGER managed_stripe_state_immutable BEFORE UPDATE OR DELETE ON managed_stripe_state_evidence
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON managed_stripe_state_evidence FROM PUBLIC;
