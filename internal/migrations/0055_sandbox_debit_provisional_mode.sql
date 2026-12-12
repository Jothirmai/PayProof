CREATE TABLE managed_sandbox_debit_modes (
    purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
    enabled_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER managed_sandbox_debit_mode_immutable BEFORE UPDATE OR DELETE ON managed_sandbox_debit_modes
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON managed_sandbox_debit_modes FROM PUBLIC;

ALTER TABLE provisional_grant_authorizations
    DROP CONSTRAINT provisional_grant_authorizations_provider_state_check,
    DROP CONSTRAINT provisional_grant_authorizations_safe_mode_check,
    ADD CONSTRAINT provisional_grant_provider_mode CHECK (
        (provider_state='requires_capture' AND safe_mode='operator_reference_pre_capture') OR
        (provider_state='processing' AND safe_mode='operator_sandbox_debit_processing')
    );
