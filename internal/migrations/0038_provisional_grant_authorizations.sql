CREATE TABLE provisional_grant_authorizations (
    purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
    approval_id UUID NOT NULL REFERENCES quote_approval_claims(intent_id),
    dispatch_attempt_id UUID NOT NULL,
    dispatch_phase TEXT NOT NULL DEFAULT 'provider_confirmed' CHECK(dispatch_phase='provider_confirmed'),
    stripe_account_id TEXT NOT NULL,
    payment_id TEXT NOT NULL,
    provider_state TEXT NOT NULL CHECK(provider_state='requires_capture'),
    currency CHAR(3) NOT NULL,
    authorized_minor BIGINT NOT NULL CHECK(authorized_minor>0),
    safe_mode TEXT NOT NULL CHECK(safe_mode='operator_reference_pre_capture'),
    effect TEXT NOT NULL CHECK(effect='grant_provisional_entitlement'),
    destination TEXT NOT NULL CHECK(destination='postgres_reference_entitlements'),
    effect_key TEXT NOT NULL UNIQUE CHECK(effect_key='grant-provisional-entitlement:'||purchase_id::text),
    authorized_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY(dispatch_attempt_id,dispatch_phase) REFERENCES payment_dispatch_expiry_journal(attempt_id,phase)
);
CREATE TRIGGER provisional_grant_authorizations_immutable BEFORE UPDATE OR DELETE ON provisional_grant_authorizations
    FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
REVOKE ALL ON provisional_grant_authorizations FROM PUBLIC;
