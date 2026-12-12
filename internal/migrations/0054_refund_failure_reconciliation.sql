CREATE TABLE stripe_refund_failure_reconciliations (
    refund_id TEXT PRIMARY KEY REFERENCES stripe_refunds(provider_refund_id),
    provider_event_id UUID NOT NULL UNIQUE REFERENCES provider_events(id),
    purchase_id UUID NOT NULL REFERENCES approved_quotes(purchase_id),
    amount_minor BIGINT NOT NULL CHECK(amount_minor>0),
    debit_id TEXT UNIQUE,
    credit_id TEXT UNIQUE,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    CHECK ((debit_id IS NULL) = (credit_id IS NULL)),
    CHECK (debit_id <> credit_id)
);
CREATE TRIGGER stripe_refund_failure_reconciliation_immutable BEFORE UPDATE OR DELETE ON stripe_refund_failure_reconciliations
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON stripe_refund_failure_reconciliations FROM PUBLIC;

CREATE OR REPLACE FUNCTION guard_managed_purchase_financial_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM approved_quotes WHERE purchase_id=NEW.id) AND (
        OLD.state IN ('refunded','canceled') OR
        (OLD.state='partially_refunded' AND NEW.state<>'refunded') OR
        (OLD.state='succeeded' AND NEW.state NOT IN ('partially_refunded','refunded'))
    ) THEN
        IF OLD.state IN ('refunded','partially_refunded') AND NEW.state IN ('partially_refunded','succeeded') AND EXISTS (
            SELECT 1 FROM stripe_refund_failure_reconciliations x JOIN stripe_refunds r ON r.provider_refund_id=x.refund_id
            JOIN payment_attempts a ON a.id=r.payment_attempt_id AND a.purchase_id=x.purchase_id
            JOIN provider_events e ON e.id=x.provider_event_id AND e.provider_object_id=r.provider_refund_id
            JOIN ledger_entries l ON l.purchase_id=x.purchase_id AND l.source='stripe' AND l.source_ref=x.refund_id
                AND l.entry_type='refund_failure' AND l.amount_minor=x.amount_minor AND l.currency=r.currency
            WHERE x.purchase_id=NEW.id AND x.provider_event_id::text=current_setting('intentguard.stripe_refund_failure_event',true)
              AND x.debit_id IS NOT NULL AND r.state='failed' AND a.state='succeeded'
              AND e.verified_signature AND e.provider='stripe' AND e.origin='stripe_sandbox'
              AND e.event_type IN ('refund.failed','refund.updated','refund.created') AND e.payment_status='failed'
              AND e.provider_payment_id=a.provider_payment_id AND e.stripe_charge_id=a.stripe_charge_id
              AND ((NEW.state='succeeded' AND a.refunded_minor=0) OR (NEW.state='partially_refunded' AND a.refunded_minor>0))
        ) THEN RETURN NEW;
        END IF;
        RAISE EXCEPTION 'managed purchase financial state cannot regress';
    END IF;
    RETURN NEW;
END;
$$;
