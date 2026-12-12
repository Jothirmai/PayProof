CREATE TABLE checkout_creation_evidence (
    sequence BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_key TEXT NOT NULL REFERENCES payment_requests(request_key) ON DELETE RESTRICT,
    phase TEXT NOT NULL CHECK (phase IN ('prepared','possibly_sent','provider_confirmed','provider_inconclusive','reconciled')),
    provider_payment_id TEXT,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE FUNCTION record_checkout_creation_evidence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        INSERT INTO checkout_creation_evidence(request_key,phase,provider_payment_id)
        VALUES (NEW.request_key,NEW.creation_state,NEW.provider_payment_id);
    ELSIF OLD.creation_state IS DISTINCT FROM NEW.creation_state THEN
        INSERT INTO checkout_creation_evidence(request_key,phase,provider_payment_id)
        VALUES (NEW.request_key,NEW.creation_state,NEW.provider_payment_id);
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER checkout_creation_evidence_record AFTER INSERT OR UPDATE ON payment_requests
    FOR EACH ROW EXECUTE FUNCTION record_checkout_creation_evidence();

CREATE FUNCTION reject_payment_evidence_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'payment evidence is append-only';
END;
$$;
CREATE TRIGGER checkout_creation_evidence_immutable BEFORE UPDATE OR DELETE ON checkout_creation_evidence
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON checkout_creation_evidence FROM PUBLIC;

