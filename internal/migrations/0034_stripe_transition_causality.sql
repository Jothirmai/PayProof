ALTER TABLE managed_stripe_state_evidence ADD COLUMN provider_event_id UUID REFERENCES provider_events(id);

CREATE OR REPLACE FUNCTION record_managed_stripe_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE cause UUID;
BEGIN
    IF NEW.provider<>'stripe' OR NOT EXISTS (SELECT 1 FROM approved_quotes WHERE purchase_id=NEW.purchase_id) THEN
        RETURN NEW;
    END IF;
    IF TG_OP='INSERT' THEN
        INSERT INTO managed_stripe_state_evidence(attempt_id,state) VALUES (NEW.id,NEW.state);
    ELSIF NEW.state IS DISTINCT FROM OLD.state THEN
        IF OLD.state IN ('succeeded','canceled') THEN
            RAISE EXCEPTION 'managed Stripe attempt terminal state cannot regress';
        END IF;
        IF NEW.state NOT IN ('pending','processing','payment_failed','succeeded','canceled') THEN
            RAISE EXCEPTION 'unknown managed Stripe attempt state';
        END IF;
        cause := NULLIF(current_setting('intentguard.stripe_transition_event',true),'')::uuid;
        IF cause IS NOT NULL AND NOT EXISTS (
            SELECT 1 FROM provider_events e WHERE e.id=cause AND e.provider='stripe' AND e.origin='stripe_sandbox'
                AND e.verified_signature AND e.provider_payment_id=NEW.provider_payment_id
                AND e.event_type=CASE NEW.state
                    WHEN 'succeeded' THEN 'payment_intent.succeeded'
                    WHEN 'payment_failed' THEN 'payment_intent.payment_failed'
                    WHEN 'canceled' THEN 'payment_intent.canceled'
                END
        ) THEN
            RAISE EXCEPTION 'Stripe transition does not match its authenticated event';
        END IF;
        INSERT INTO managed_stripe_state_evidence(attempt_id,previous_state,state,provider_event_id)
        VALUES (NEW.id,OLD.state,NEW.state,cause);
    END IF;
    RETURN NEW;
END;
$$;
