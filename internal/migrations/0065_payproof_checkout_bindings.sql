ALTER TABLE approved_quotes ADD UNIQUE (purchase_id, request_key);

CREATE TABLE at_checkout_bindings (
    scope_id uuid NOT NULL,
    grant_id uuid NOT NULL,
    purchase_id uuid NOT NULL UNIQUE REFERENCES purchases (id),
    core_intent_id uuid NOT NULL UNIQUE REFERENCES intents (id),
    request_key text GENERATED ALWAYS AS ('payproof-checkout-' || replace(grant_id::text,'-','')) STORED,
    PRIMARY KEY (scope_id, grant_id),
    FOREIGN KEY (scope_id, grant_id) REFERENCES at_payment_decisions (scope_id, grant_id),
    FOREIGN KEY (purchase_id, request_key) REFERENCES approved_quotes (purchase_id, request_key)
);

CREATE TRIGGER at_checkout_bindings_immutable BEFORE UPDATE OR DELETE ON at_checkout_bindings
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

CREATE FUNCTION payproof_checkout_marked(target uuid) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER AS $$
    SELECT EXISTS (SELECT 1 FROM at_checkout_bindings WHERE purchase_id=target);
$$;

-- Keep this volatile so a write gate sees a fresh snapshot after waiting for
-- the session lock shared by authorization, session close and approval revoke.
CREATE FUNCTION payproof_grant_current(scope uuid, controller uuid, grant_ref uuid) RETURNS boolean
LANGUAGE sql VOLATILE SECURITY DEFINER AS $$
    SELECT EXISTS (
        SELECT 1
        FROM at_payment_decisions d
        JOIN at_intent_snapshots i ON i.scope_id=d.scope_id AND i.id=d.intent_id
        JOIN at_sessions s ON s.scope_id=d.scope_id AND s.id=d.session_id
        JOIN at_agents a ON a.scope_id=s.scope_id AND a.id=s.agent_id
        JOIN at_principals p ON p.scope_id=d.scope_id AND p.id=d.controller_id
        JOIN at_approval_bindings b ON b.scope_id=d.scope_id AND b.id=d.approval_id
        JOIN at_catalog_merchants m ON m.scope_id=d.scope_id AND m.merchant_id=i.terms->>'merchant_id'
        WHERE d.scope_id=scope AND d.controller_id=controller AND d.grant_id=grant_ref AND d.decision='allow'
          AND d.reserved_minor=(i.terms->>'amount_minor')::bigint
          AND s.terminal_state IS NULL AND a.disabled_at IS NULL AND p.disabled_at IS NULL AND p.role='controller'
          AND LEAST(d.expires_at, b.expires_at, s.expires_at, i.expires_at)>clock_timestamp()
          AND NOT EXISTS (
              SELECT 1 FROM at_approval_revocations r WHERE r.scope_id=b.scope_id AND r.approval_id=b.id
          )
          AND m.stripe_account_id=i.terms->>'stripe_account_id' AND m.currency=i.terms->>'currency'
          AND m.tax_minor=COALESCE((i.terms->'components'->>'tax_minor')::bigint, 0)
          AND m.shipping_minor=COALESCE((i.terms->'components'->>'shipping_minor')::bigint, 0)
          AND m.fees_minor=COALESCE((i.terms->'components'->>'fees_minor')::bigint, 0)
          AND NOT EXISTS (
              SELECT 1 FROM jsonb_array_elements(i.terms->'lines') line
              LEFT JOIN at_catalog_prices cp
                ON cp.scope_id=m.scope_id AND cp.merchant_id=m.merchant_id AND cp.item_id=line->>'item_id'
              WHERE cp.unit_price_minor IS DISTINCT FROM (line->>'unit_price_minor')::bigint
          )
    );
$$;

CREATE FUNCTION payproof_checkout_allowed(target uuid, scope uuid, controller uuid, grant_ref uuid, lock_session boolean)
RETURNS boolean LANGUAGE plpgsql VOLATILE SECURITY DEFINER AS $$
BEGIN
    IF lock_session THEN
        PERFORM s.id FROM at_checkout_bindings cb
        JOIN at_payment_decisions d ON d.scope_id=cb.scope_id AND d.grant_id=cb.grant_id
        JOIN at_sessions s ON s.scope_id=d.scope_id AND s.id=d.session_id
        WHERE cb.purchase_id=target AND cb.scope_id=scope AND cb.grant_id=grant_ref AND d.controller_id=controller
        FOR UPDATE OF s;
        IF NOT FOUND THEN
            RETURN false;
        END IF;
    END IF;
    RETURN EXISTS (
        SELECT 1 FROM at_checkout_bindings cb JOIN purchases p ON p.id=cb.purchase_id AND p.intent_id=cb.core_intent_id
        WHERE cb.purchase_id=target AND cb.scope_id=scope AND cb.grant_id=grant_ref
          AND NOT EXISTS (SELECT 1 FROM managed_sandbox_debit_modes m WHERE m.purchase_id=target)
    ) AND payproof_grant_current(scope, controller, grant_ref);
END;
$$;

-- Each installation can use a different application schema. Pin the definer
-- functions to that schema and resolve builtins before any application objects.
DO $$
DECLARE installation name := current_schema();
BEGIN
    EXECUTE format('ALTER FUNCTION %I.payproof_checkout_marked(uuid) SET search_path TO pg_catalog,%I,pg_temp', installation, installation);
    EXECUTE format('ALTER FUNCTION %I.payproof_grant_current(uuid,uuid,uuid) SET search_path TO pg_catalog,%I,pg_temp', installation, installation);
    EXECUTE format('ALTER FUNCTION %I.payproof_checkout_allowed(uuid,uuid,uuid,uuid,boolean) SET search_path TO pg_catalog,%I,pg_temp', installation, installation);
END;
$$;
