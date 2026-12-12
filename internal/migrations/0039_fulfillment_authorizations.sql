CREATE TABLE post_capture_fulfillment_authorizations (
    purchase_id UUID PRIMARY KEY REFERENCES single_use_capture_consumption(purchase_id),
    authorized_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE VIEW verified_fulfillment_capture_evidence AS
SELECT c.*
FROM single_use_capture_consumption c
JOIN approved_quotes q USING(purchase_id)
JOIN quote_approval_claims a ON a.intent_id=c.intent_id AND a.purchase_id=c.purchase_id
JOIN approved_payment_dispatches d ON d.purchase_id=c.purchase_id AND d.request_key=c.capture_request_key
    AND d.operation='capture' AND d.payment_id=c.payment_id AND d.amount_minor=c.amount_minor
    AND d.quote_fingerprint=q.request_fingerprint
JOIN provider_events e ON e.id=c.provider_event_id
WHERE e.provider='stripe' AND e.origin='stripe_sandbox' AND e.verified_signature
    AND e.provider_event_id IS NOT NULL
    AND e.event_type='payment_intent.succeeded' AND e.payment_status='succeeded'
    AND e.provider_payment_id=c.payment_id AND e.stripe_charge_id=c.charge_id
    AND e.amount_received_minor=c.amount_minor AND e.currency=c.currency
    AND q.stripe_account_id=c.stripe_account_id AND q.currency=c.currency AND c.amount_minor<=q.amount_minor
    AND NOT EXISTS (SELECT 1 FROM stripe_delivery_conflicts f WHERE f.provider_event_id=e.id)
    AND (e.stripe_account_id=c.stripe_account_id OR (
        e.stripe_account_id IS NULL AND EXISTS (
            SELECT 1 FROM stripe_capture_recoveries r
            WHERE r.provider_event_id=e.id AND r.purchase_id=c.purchase_id
              AND r.payment_id=c.payment_id AND r.account_id=c.stripe_account_id
              AND r.charge_id=c.charge_id AND r.amount_minor=c.amount_minor AND r.currency=c.currency
        )
    ));
CREATE TRIGGER post_capture_fulfillment_authorizations_immutable
    BEFORE UPDATE OR DELETE ON post_capture_fulfillment_authorizations
    FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

CREATE FUNCTION require_fulfillment_authorization() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME='reference_external_entitlements' THEN
        IF EXISTS (SELECT 1 FROM quote_approval_claims WHERE purchase_id=NEW.purchase_id)
           AND NOT EXISTS (SELECT 1 FROM provisional_grant_authorizations WHERE purchase_id=NEW.purchase_id) THEN
            RAISE EXCEPTION 'managed provisional effect requires authorization';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME='external_fulfillment_jobs' THEN
        IF NEW.operation<>'grant' THEN RETURN NEW; END IF;
        IF NEW.effect_key<>'fulfillment:grant:'||NEW.purchase_id::text THEN
            RAISE EXCEPTION 'external grant key does not match its purchase';
        END IF;
    ELSIF TG_TABLE_NAME='inventory_reservations' THEN
        IF NEW.status<>'consumed' THEN RETURN NEW; END IF;
    ELSIF TG_TABLE_NAME='business_effects' THEN
        IF NEW.effect_type<>'sandbox_receipt' OR NOT EXISTS
            (SELECT 1 FROM quote_approval_claims WHERE purchase_id=NEW.purchase_id) THEN RETURN NEW; END IF;
        IF NEW.effect_key<>'purchase_receipt' THEN RAISE EXCEPTION 'unexpected receipt key'; END IF;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM post_capture_fulfillment_authorizations a
                   JOIN verified_fulfillment_capture_evidence c USING(purchase_id) WHERE a.purchase_id=NEW.purchase_id) THEN
        RAISE EXCEPTION 'post-capture effect requires authorization';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER receipt_fulfillment_authorized BEFORE INSERT ON business_effects
    FOR EACH ROW EXECUTE FUNCTION require_fulfillment_authorization();
CREATE TRIGGER local_entitlement_fulfillment_authorized BEFORE INSERT ON local_entitlements
    FOR EACH ROW EXECUTE FUNCTION require_fulfillment_authorization();
CREATE TRIGGER local_item_fulfillment_authorized BEFORE INSERT ON local_entitlement_items
    FOR EACH ROW EXECUTE FUNCTION require_fulfillment_authorization();
CREATE TRIGGER inventory_consumption_authorized BEFORE UPDATE OF status ON inventory_reservations
    FOR EACH ROW EXECUTE FUNCTION require_fulfillment_authorization();
CREATE TRIGGER external_grant_authorized BEFORE INSERT ON external_fulfillment_jobs
    FOR EACH ROW EXECUTE FUNCTION require_fulfillment_authorization();
CREATE TRIGGER reference_provisional_grant_authorized BEFORE INSERT ON reference_external_entitlements
    FOR EACH ROW EXECUTE FUNCTION require_fulfillment_authorization();
REVOKE ALL ON post_capture_fulfillment_authorizations,verified_fulfillment_capture_evidence FROM PUBLIC;
