ALTER TABLE approved_quotes
  ADD COLUMN tax_minor BIGINT NOT NULL DEFAULT 0 CHECK (tax_minor >= 0),
  ADD COLUMN shipping_minor BIGINT NOT NULL DEFAULT 0 CHECK (shipping_minor >= 0),
  ADD COLUMN fees_minor BIGINT NOT NULL DEFAULT 0 CHECK (fees_minor >= 0),
  ADD CHECK (tax_minor::numeric + shipping_minor + fees_minor < amount_minor);

CREATE OR REPLACE FUNCTION verify_approved_cart_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM 1 FROM intents WHERE id=NEW.intent_id FOR UPDATE;
  IF NOT EXISTS (
    SELECT 1 FROM approved_quotes q JOIN approved_quote_lines line USING (purchase_id)
    JOIN purchases p ON p.id=q.purchase_id JOIN intents i ON i.id=p.intent_id
    WHERE q.purchase_id=NEW.purchase_id AND i.id=NEW.intent_id AND q.amount_minor<=i.max_total_minor
    GROUP BY q.quantity,q.amount_minor,q.tax_minor,q.shipping_minor,q.fees_minor
    HAVING sum(line.quantity)=q.quantity
       AND sum(line.quantity::numeric*line.unit_price_minor)+q.tax_minor+q.shipping_minor+q.fees_minor=q.amount_minor
  ) THEN RAISE EXCEPTION 'quote claim does not match canonical payable total and ceiling'; END IF;
  RETURN NEW;
END;
$$;

CREATE FUNCTION guard_approved_amount_ceiling() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM quote_approval_claims WHERE intent_id=OLD.id) THEN
    RAISE EXCEPTION 'approved amount ceiling is immutable';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER approved_amount_ceiling_immutable BEFORE UPDATE OF max_total_minor ON intents
  FOR EACH ROW WHEN (OLD.max_total_minor IS DISTINCT FROM NEW.max_total_minor)
  EXECUTE FUNCTION guard_approved_amount_ceiling();
