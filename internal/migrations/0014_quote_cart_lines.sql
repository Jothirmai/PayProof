ALTER TABLE approved_quotes DROP CONSTRAINT approved_quotes_check;
ALTER TABLE approved_quotes ADD CHECK (amount_minor > 0);
CREATE TABLE approved_quote_lines (
  purchase_id UUID NOT NULL REFERENCES approved_quotes(purchase_id),
  item_id TEXT NOT NULL CHECK (item_id <> ''),
  quantity BIGINT NOT NULL CHECK (quantity > 0),
  unit_price_minor BIGINT NOT NULL CHECK (unit_price_minor > 0),
  PRIMARY KEY (purchase_id,item_id)
);
INSERT INTO approved_quote_lines SELECT purchase_id,item_id,quantity,unit_price_minor FROM approved_quotes;
CREATE TRIGGER approved_quote_lines_immutable BEFORE UPDATE OR DELETE ON approved_quote_lines
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

CREATE TABLE local_entitlement_items (
  purchase_id UUID NOT NULL REFERENCES local_entitlements(purchase_id),
  item_id TEXT NOT NULL,
  quantity BIGINT NOT NULL CHECK (quantity > 0),
  reversed_quantity BIGINT NOT NULL DEFAULT 0 CHECK (reversed_quantity BETWEEN 0 AND quantity),
  PRIMARY KEY (purchase_id,item_id),
  FOREIGN KEY (purchase_id,item_id) REFERENCES approved_quote_lines(purchase_id,item_id)
);
INSERT INTO local_entitlement_items(purchase_id,item_id,quantity,reversed_quantity)
SELECT e.purchase_id,q.item_id,e.quantity,e.reversed_quantity
FROM local_entitlements e JOIN approved_quotes q ON q.purchase_id=e.purchase_id;
REVOKE ALL ON approved_quote_lines,local_entitlement_items FROM PUBLIC;

CREATE FUNCTION guard_approved_cart_line_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM quote_approval_claims WHERE purchase_id=NEW.purchase_id) THEN
    RAISE EXCEPTION 'approved cart lines are immutable';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER approved_quote_lines_no_append BEFORE INSERT ON approved_quote_lines
  FOR EACH ROW EXECUTE FUNCTION guard_approved_cart_line_insert();

CREATE FUNCTION verify_approved_cart_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM approved_quotes q JOIN approved_quote_lines line USING (purchase_id)
    JOIN purchases p ON p.id=q.purchase_id
    WHERE q.purchase_id=NEW.purchase_id AND p.intent_id=NEW.intent_id
    GROUP BY q.quantity,q.amount_minor
    HAVING sum(line.quantity)=q.quantity AND sum(line.quantity*line.unit_price_minor)=q.amount_minor
  ) THEN RAISE EXCEPTION 'quote claim does not match canonical cart'; END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER quote_approval_claim_cart BEFORE INSERT ON quote_approval_claims
  FOR EACH ROW EXECUTE FUNCTION verify_approved_cart_claim();
