CREATE TABLE legacy_approval_replay_dispositions (
    sequence BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    original_approval_id UUID NOT NULL REFERENCES approvals(id),
    rejected_approval_id UUID NOT NULL,
    rejected_intent_id UUID NOT NULL,
    rejected_nonce_digest BYTEA NOT NULL CHECK (octet_length(rejected_nonce_digest)=32),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER legacy_approval_replay_immutable BEFORE UPDATE OR DELETE ON legacy_approval_replay_dispositions
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON legacy_approval_replay_dispositions FROM PUBLIC;

-- The result is returned as data so the caller can commit a recorded rejection.
CREATE FUNCTION register_legacy_approval(candidate UUID, intent UUID, digest BYTEA) RETURNS TEXT
LANGUAGE plpgsql AS $$
DECLARE
    original UUID;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_class WHERE oid='approvals'::regclass
          AND relowner=(SELECT oid FROM pg_roles WHERE rolname=session_user)) THEN
        RAISE EXCEPTION 'authenticated approvals table owner required' USING ERRCODE='42501';
    END IF;
    IF candidate IS NULL OR intent IS NULL OR digest IS NULL OR octet_length(digest)<>32 THEN
        RAISE EXCEPTION 'approval identity and SHA-256 nonce digest required' USING ERRCODE='22023';
    END IF;
    PERFORM 1 FROM intents WHERE id=intent AND status='APPROVED' AND expires_at>clock_timestamp() FOR UPDATE;
    IF FOUND THEN
        INSERT INTO approvals(id,intent_id,nonce_digest,status,granted_at)
        VALUES (candidate,intent,digest,'GRANTED',clock_timestamp()) ON CONFLICT DO NOTHING;
        IF FOUND THEN RETURN 'registered'; END IF;
    END IF;
    SELECT id INTO original FROM approvals WHERE nonce_digest=digest OR id=candidate
        ORDER BY (nonce_digest=digest) DESC LIMIT 1;
    IF original IS NULL THEN RETURN 'inactive_intent'; END IF;
    INSERT INTO legacy_approval_replay_dispositions(original_approval_id,rejected_approval_id,rejected_intent_id,rejected_nonce_digest)
        VALUES (original,candidate,intent,digest);
    RETURN 'replay_rejected';
END;
$$;
REVOKE ALL ON FUNCTION register_legacy_approval(UUID,UUID,BYTEA) FROM PUBLIC;
