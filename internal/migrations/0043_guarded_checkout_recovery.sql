ALTER TABLE payment_requests ADD COLUMN checkout_wire_guarded BOOLEAN NOT NULL DEFAULT false;

CREATE FUNCTION guard_checkout_wire_policy() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.checkout_wire_guarded IS DISTINCT FROM OLD.checkout_wire_guarded THEN
        RAISE EXCEPTION 'checkout wire policy is immutable';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER checkout_wire_policy_immutable BEFORE UPDATE OF checkout_wire_guarded ON payment_requests
    FOR EACH ROW EXECUTE FUNCTION guard_checkout_wire_policy();
