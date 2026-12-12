CREATE TABLE managed_checkout_provenance (
    purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
    approval_id UUID NOT NULL REFERENCES quote_approval_claims(intent_id),
    stripe_account_id TEXT NOT NULL,
    request_fingerprint TEXT NOT NULL CHECK (request_fingerprint ~ '^[a-f0-9]{64}$'),
    cart_hash BYTEA NOT NULL CHECK (octet_length(cart_hash)=32),
    field_sources JSONB NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER managed_checkout_provenance_immutable BEFORE UPDATE OR DELETE ON managed_checkout_provenance
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();

CREATE TABLE managed_revocation_evidence (
    sequence BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    intent_id UUID NOT NULL REFERENCES intents(id),
    legacy_approval_id UUID REFERENCES approvals(id),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER managed_revocation_evidence_immutable BEFORE UPDATE OR DELETE ON managed_revocation_evidence
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
CREATE FUNCTION record_managed_revocation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME='intents' THEN
        IF NEW.status='REVOKED' AND OLD.status IS DISTINCT FROM NEW.status THEN
            INSERT INTO managed_revocation_evidence(intent_id) VALUES (NEW.id);
        END IF;
    ELSIF (NEW.status='REVOKED' OR NEW.revoked_at IS NOT NULL)
        AND (TG_OP='INSERT' OR (OLD.status IS DISTINCT FROM 'REVOKED' AND OLD.revoked_at IS NULL)) THEN
        PERFORM 1 FROM intents WHERE id=NEW.intent_id FOR UPDATE;
        INSERT INTO managed_revocation_evidence(intent_id,legacy_approval_id) VALUES (NEW.intent_id,NEW.id);
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER managed_intent_revocation_record AFTER UPDATE OF status ON intents
    FOR EACH ROW EXECUTE FUNCTION record_managed_revocation();
CREATE TRIGGER managed_approval_revocation_record AFTER INSERT OR UPDATE OF status,revoked_at ON approvals
    FOR EACH ROW EXECUTE FUNCTION record_managed_revocation();
REVOKE ALL ON managed_checkout_provenance,managed_revocation_evidence FROM PUBLIC;

CREATE TABLE managed_approval_replay_evidence (
    sequence BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    approval_id UUID NOT NULL REFERENCES quote_approval_claims(intent_id),
    winning_purchase_id UUID NOT NULL REFERENCES approved_quotes(purchase_id),
    rejected_purchase_id UUID NOT NULL REFERENCES purchases(id),
    rejected_key_hash BYTEA NOT NULL CHECK (octet_length(rejected_key_hash)=32),
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER managed_approval_replay_evidence_immutable BEFORE UPDATE OR DELETE ON managed_approval_replay_evidence
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON managed_approval_replay_evidence FROM PUBLIC;
