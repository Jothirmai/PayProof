CREATE FUNCTION retain_payproof_ledger_posting() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$
BEGIN
    IF EXISTS(SELECT 1 FROM at_checkout_bindings WHERE purchase_id=OLD.purchase_id) THEN
      RAISE EXCEPTION 'PayProof ledger postings require compensating entries';
    END IF;
    IF TG_OP='UPDATE' THEN
      IF EXISTS(SELECT 1 FROM at_checkout_bindings WHERE purchase_id=NEW.purchase_id) THEN
        RAISE EXCEPTION 'cannot move a posting into a PayProof ledger';
      END IF;
      RETURN NEW;
    END IF;
    RETURN OLD;
END;
$$;

CREATE TRIGGER retain_payproof_ledger_posting BEFORE UPDATE OR DELETE ON ledger_entries
  FOR EACH ROW EXECUTE FUNCTION retain_payproof_ledger_posting();

DO $$ BEGIN
  EXECUTE format('ALTER FUNCTION %I.retain_payproof_ledger_posting() SET search_path TO pg_catalog,%I,pg_temp', current_schema(), current_schema());
END $$;
