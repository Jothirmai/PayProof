CREATE TABLE managed_sandbox_card_fixtures (
    purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
    fixture TEXT NOT NULL CHECK (fixture IN ('decline','pending_refund','appeal')),
    enabled_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER managed_sandbox_card_fixture_immutable BEFORE UPDATE OR DELETE ON managed_sandbox_card_fixtures
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON managed_sandbox_card_fixtures FROM PUBLIC;
