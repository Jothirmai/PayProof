CREATE FUNCTION preserve_legacy_approval_nonce() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        RAISE EXCEPTION 'issued approval nonce must be retained';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.intent_id IS DISTINCT FROM OLD.intent_id OR
        NEW.nonce_digest IS DISTINCT FROM OLD.nonce_digest THEN
        RAISE EXCEPTION 'issued approval nonce identity is immutable';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER legacy_approval_nonce_retention BEFORE UPDATE OR DELETE ON approvals
    FOR EACH ROW EXECUTE FUNCTION preserve_legacy_approval_nonce();
