CREATE TABLE managed_checkout_replay_gate (
    purchase_id UUID PRIMARY KEY REFERENCES managed_checkout_wire_evidence(purchase_id),
    request_sha256 BYTEA NOT NULL CHECK (octet_length(request_sha256)=32),
    checked_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER managed_checkout_replay_gate_immutable BEFORE UPDATE OR DELETE ON managed_checkout_replay_gate
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON managed_checkout_replay_gate FROM PUBLIC;
