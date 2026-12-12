CREATE TABLE compensation_observations (
    effect_key TEXT NOT NULL REFERENCES compensation_jobs(effect_key),
    attempt INTEGER NOT NULL CHECK (attempt>0),
    request_disposition TEXT NOT NULL CHECK (request_disposition IN ('not_sent','accepted','uncertain')),
    destination_disposition TEXT NOT NULL CHECK (destination_disposition IN ('applied','not_applied','unavailable','conflict')),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (effect_key,attempt)
);
CREATE TRIGGER compensation_observations_immutable BEFORE UPDATE OR DELETE ON compensation_observations
    FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
CREATE FUNCTION check_compensation_completion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.state='completed' AND (TG_OP='INSERT' OR OLD.state IS DISTINCT FROM NEW.state)
       AND NOT EXISTS (SELECT 1 FROM compensation_observations
           WHERE effect_key=NEW.effect_key AND attempt=NEW.attempts AND destination_disposition='applied') THEN
        RAISE EXCEPTION 'compensation completion requires durable destination evidence';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER compensation_completion_evidence BEFORE INSERT OR UPDATE OF state ON compensation_jobs
    FOR EACH ROW EXECUTE FUNCTION check_compensation_completion();
REVOKE ALL ON compensation_observations FROM PUBLIC;
