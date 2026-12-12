CREATE FUNCTION reject_legacy_approval_reactivation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS DISTINCT FROM OLD.revoked_at)
        OR (OLD.consumed_at IS NOT NULL AND NEW.consumed_at IS DISTINCT FROM OLD.consumed_at)
        OR ((OLD.status IN ('REVOKED','CONSUMED','EXPIRED') OR OLD.revoked_at IS NOT NULL OR OLD.consumed_at IS NOT NULL)
            AND NEW.status IN ('GRANTED','RESERVED'))
        OR (OLD.status='RESERVED' AND NEW.status='GRANTED') THEN
        RAISE LOG 'intentguard_legacy_approval_reactivation id=% intent=% prior=% proposed=%',
            OLD.id, OLD.intent_id, OLD.status, NEW.status;
        RAISE EXCEPTION 'legacy approval cannot regain spend authority';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER legacy_approval_terminal_replay BEFORE UPDATE ON approvals
    FOR EACH ROW EXECUTE FUNCTION reject_legacy_approval_reactivation();
