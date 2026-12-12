CREATE OR REPLACE FUNCTION check_compensation_completion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        IF OLD.state='completed' THEN
            RAISE EXCEPTION 'completed compensation must retain its disposition';
        END IF;
        RETURN OLD;
    END IF;
    IF TG_OP='UPDATE' THEN
        IF NEW.effect_key IS DISTINCT FROM OLD.effect_key OR NEW.purchase_id IS DISTINCT FROM OLD.purchase_id THEN
            RAISE EXCEPTION 'compensation effect identity is immutable';
        END IF;
        IF NEW.attempts<OLD.attempts OR (OLD.state='completed' AND
            (NEW.state IS DISTINCT FROM OLD.state OR NEW.attempts IS DISTINCT FROM OLD.attempts)) THEN
            RAISE EXCEPTION 'compensation cannot regress a committed attempt or completion';
        END IF;
        IF NEW.state IS NOT DISTINCT FROM OLD.state AND NEW.attempts IS NOT DISTINCT FROM OLD.attempts THEN
            RETURN NEW;
        END IF;
    END IF;
    IF NEW.state='completed' AND NOT EXISTS (SELECT 1 FROM compensation_observations
        WHERE effect_key=NEW.effect_key AND attempt=NEW.attempts AND destination_disposition='applied') THEN
        RAISE EXCEPTION 'compensation completion requires durable destination evidence';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER compensation_completion_evidence ON compensation_jobs;
CREATE TRIGGER compensation_completion_evidence BEFORE INSERT OR UPDATE OR DELETE ON compensation_jobs
    FOR EACH ROW EXECUTE FUNCTION check_compensation_completion();
