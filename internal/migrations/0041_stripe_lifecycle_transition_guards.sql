-- Validate new transitions at the storage boundary without rewriting history.
CREATE OR REPLACE FUNCTION record_managed_stripe_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    cause UUID;
    quote approved_quotes%ROWTYPE;
BEGIN
    IF NEW.provider<>'stripe' THEN
        RETURN NEW;
    END IF;
    SELECT * INTO quote FROM approved_quotes WHERE purchase_id=NEW.purchase_id;
    IF NOT FOUND THEN
        RETURN NEW;
    END IF;
    IF TG_OP='INSERT' THEN
        IF NEW.state<>'pending' THEN
            RAISE EXCEPTION 'managed Stripe attempt must start pending';
        END IF;
        INSERT INTO managed_stripe_state_evidence(attempt_id,state) VALUES (NEW.id,NEW.state);
        RETURN NEW;
    END IF;
    IF NEW.state IS NOT DISTINCT FROM OLD.state THEN
        RETURN NEW;
    END IF;
    IF OLD.state IN ('succeeded','canceled') THEN
        RAISE EXCEPTION 'managed Stripe attempt terminal state cannot regress';
    END IF;
    IF OLD.state NOT IN ('pending','processing','payment_failed') OR NEW.state NOT IN ('succeeded','canceled','payment_failed') THEN
        RAISE EXCEPTION 'illegal managed Stripe attempt transition';
    END IF;
    cause := NULLIF(current_setting('intentguard.stripe_transition_event',true),'')::uuid;
    IF cause IS NULL THEN
        IF NEW.state <> 'canceled' OR NOT EXISTS (
            SELECT 1 FROM inventory_cancellation_observations o WHERE o.attempt_id=NEW.id
              AND o.stripe_account_id=quote.stripe_account_id AND o.payment_id=NEW.provider_payment_id
              AND o.currency=quote.currency AND o.authorized_minor=quote.amount_minor
        ) THEN
            RAISE EXCEPTION 'managed Stripe transition requires authenticated evidence';
        END IF;
    ELSIF NOT EXISTS (
        SELECT 1 FROM provider_events e WHERE e.id=cause AND e.provider='stripe' AND e.origin='stripe_sandbox'
          AND e.verified_signature AND e.provider_payment_id=NEW.provider_payment_id AND e.currency=quote.currency
          AND ((NEW.state='succeeded' AND e.event_type='payment_intent.succeeded' AND e.payment_status='succeeded'
                  AND e.stripe_charge_id=NEW.stripe_charge_id AND e.amount_received_minor>0)
            OR (NEW.state='payment_failed' AND e.event_type='payment_intent.payment_failed' AND e.payment_status='requires_payment_method'
                  AND e.object_amount_minor=quote.amount_minor)
            OR (NEW.state='canceled' AND e.event_type='payment_intent.canceled' AND e.payment_status='canceled'
                  AND e.object_amount_minor=quote.amount_minor))
          AND (e.stripe_account_id=quote.stripe_account_id OR (e.stripe_account_id IS NULL AND NEW.state='succeeded' AND EXISTS (
                SELECT 1 FROM stripe_capture_recoveries r WHERE r.provider_event_id=e.id AND r.purchase_id=NEW.purchase_id
                  AND r.payment_id=NEW.provider_payment_id AND r.account_id=quote.stripe_account_id AND r.currency=quote.currency
                  AND r.charge_id=NEW.stripe_charge_id AND r.amount_minor=e.amount_received_minor)))
    ) THEN
        RAISE EXCEPTION 'Stripe transition does not match its authenticated event';
    END IF;
    INSERT INTO managed_stripe_state_evidence(attempt_id,previous_state,state,provider_event_id)
    VALUES (NEW.id,OLD.state,NEW.state,cause);
    RETURN NEW;
END;
$$;

CREATE FUNCTION guard_managed_purchase_financial_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM approved_quotes WHERE purchase_id=NEW.id) AND (
        OLD.state IN ('refunded','canceled') OR
        (OLD.state='partially_refunded' AND NEW.state<>'refunded') OR
        (OLD.state='succeeded' AND NEW.state NOT IN ('partially_refunded','refunded'))
    ) THEN
        RAISE EXCEPTION 'managed purchase financial state cannot regress';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER managed_purchase_financial_state BEFORE UPDATE OF state ON purchases
    FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state) EXECUTE FUNCTION guard_managed_purchase_financial_state();
