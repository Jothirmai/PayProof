-- A rejected INSERT rolls back all table writes, including any trigger row.
-- Record the conflicting identity in the server log outside that rollback.
-- The existing unique indexes still decide whether the INSERT can succeed.
CREATE FUNCTION log_legacy_approval_replay() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    original UUID;
    nonce_key BIGINT;
    approval_key BIGINT;
BEGIN
    IF NEW.id IS NULL OR NEW.nonce_digest IS NULL THEN
        RETURN NEW;
    END IF;
    -- Match the registration function's intent-before-approval lock order.
    PERFORM 1 FROM intents WHERE id=NEW.intent_id FOR KEY SHARE;
    nonce_key := hashtextextended('intentguard:legacy-nonce:' || encode(NEW.nonce_digest,'hex'),0);
    approval_key := hashtextextended('intentguard:legacy-approval:' || NEW.id::text,0);
    PERFORM pg_advisory_xact_lock(LEAST(nonce_key,approval_key));
    PERFORM pg_advisory_xact_lock(GREATEST(nonce_key,approval_key));
    SELECT id INTO original FROM approvals WHERE nonce_digest=NEW.nonce_digest OR id=NEW.id
      ORDER BY (nonce_digest=NEW.nonce_digest) DESC LIMIT 1;
    IF original IS NOT NULL THEN
        RAISE LOG 'intentguard_legacy_approval_replay original=% candidate=% intent=% nonce_fingerprint=%',
            original, NEW.id, NEW.intent_id, encode(sha256(NEW.nonce_digest),'hex');
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER legacy_direct_replay_audit BEFORE INSERT ON approvals
    FOR EACH ROW EXECUTE FUNCTION log_legacy_approval_replay();
