CREATE TABLE managed_sandbox_appeal_gates (
    purchase_id UUID NOT NULL REFERENCES managed_sandbox_card_fixtures(purchase_id),
    dispute_id TEXT NOT NULL REFERENCES stripe_disputes(dispute_id),
    stage TEXT NOT NULL CHECK (stage IN ('initial','final')),
    request_key TEXT UNIQUE NOT NULL CHECK (request_key='intentguard-appeal-'||stage||'-'||purchase_id::text),
    request_sha256 BYTEA NOT NULL CHECK (octet_length(request_sha256)=32),
    checked_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(purchase_id,stage)
);
CREATE TRIGGER managed_sandbox_appeal_gate_immutable BEFORE UPDATE OR DELETE ON managed_sandbox_appeal_gates
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON managed_sandbox_appeal_gates FROM PUBLIC;
