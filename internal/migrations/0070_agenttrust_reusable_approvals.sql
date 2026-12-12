ALTER TABLE at_approval_bindings ADD COLUMN maximum_uses integer NOT NULL DEFAULT 1 CHECK (maximum_uses BETWEEN 1 AND 25);
ALTER TABLE at_payment_decisions ADD COLUMN use_number bigint NOT NULL DEFAULT 1 CHECK (use_number>0);
ALTER TABLE at_payment_decisions DROP CONSTRAINT at_payment_decisions_scope_id_approval_id_key;
ALTER TABLE at_payment_decisions ADD UNIQUE (scope_id,approval_id,use_number);

-- Keep the original single-use case protected even if an unexpected writer
-- supplies a different sequence. Reusable admission is serialized by session.
CREATE FUNCTION check_payproof_approval_use() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE allowed integer; ceiling numeric; in_use bigint; spending numeric;
BEGIN
    IF NEW.grant_id IS NULL THEN RETURN NEW; END IF;
    SELECT a.maximum_uses,(i.terms->>'max_total_minor')::numeric INTO STRICT allowed,ceiling
    FROM at_approval_bindings a JOIN at_intent_snapshots i ON i.scope_id=a.scope_id AND i.id=a.intent_id
    JOIN at_sessions s ON s.scope_id=i.scope_id AND s.id=i.session_id
    WHERE a.scope_id=NEW.scope_id AND a.id=NEW.approval_id FOR UPDATE OF s;
    IF allowed=1 AND NEW.use_number<>1 THEN
      RAISE EXCEPTION 'single-use approval cannot allocate another sequence';
    END IF;
    IF allowed>1 THEN
      SELECT count(*),COALESCE(sum(d.reserved_minor),0) INTO in_use,spending
      FROM at_payment_decisions d JOIN at_reservation_status r USING(scope_id,grant_id)
      WHERE d.scope_id=NEW.scope_id AND d.approval_id=NEW.approval_id AND r.state<>'released';
      IF in_use>=allowed OR spending+NEW.reserved_minor>ceiling THEN
        RAISE EXCEPTION 'reusable approval capacity exceeded';
      END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER at_payment_decisions_approved_use BEFORE INSERT ON at_payment_decisions
  FOR EACH ROW EXECUTE FUNCTION check_payproof_approval_use();

DO $$ BEGIN
  EXECUTE format('ALTER FUNCTION %I.check_payproof_approval_use() SET search_path TO pg_catalog,%I,pg_temp', current_schema(), current_schema());
END $$;
