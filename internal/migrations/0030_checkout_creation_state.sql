ALTER TABLE payment_requests ADD COLUMN creation_state TEXT NOT NULL DEFAULT 'possibly_sent';
ALTER TABLE payment_requests ADD COLUMN creation_claimed_at TIMESTAMPTZ;
UPDATE payment_requests SET creation_state='provider_confirmed' WHERE provider_payment_id IS NOT NULL;
ALTER TABLE payment_requests ADD CONSTRAINT payment_request_creation_state_valid CHECK (
    creation_state IN ('prepared','possibly_sent','provider_inconclusive','provider_confirmed')
    AND (creation_state='provider_confirmed')=(provider_payment_id IS NOT NULL)
    AND (creation_state<>'prepared' OR creation_claimed_at IS NULL)
);

CREATE FUNCTION guard_checkout_creation_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.creation_state<>'prepared' AND NEW.creation_state='prepared')
       OR (OLD.creation_state='provider_confirmed' AND NEW.creation_state<>OLD.creation_state)
       OR (OLD.creation_claimed_at IS NOT NULL AND NEW.creation_claimed_at IS DISTINCT FROM OLD.creation_claimed_at)
       OR (OLD.creation_state='prepared' AND NEW.creation_state<>'prepared'
           AND (NEW.creation_state<>'possibly_sent' OR NEW.creation_claimed_at IS NULL)) THEN
        RAISE EXCEPTION 'invalid checkout creation state transition';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER checkout_creation_state_guard BEFORE UPDATE ON payment_requests
    FOR EACH ROW EXECUTE FUNCTION guard_checkout_creation_state();
