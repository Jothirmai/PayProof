CREATE TABLE intent_product_limits (
  intent_id UUID NOT NULL REFERENCES intents(id),
  item_id TEXT NOT NULL CHECK (item_id <> ''),
  max_quantity BIGINT NOT NULL CHECK (max_quantity > 0),
  PRIMARY KEY (intent_id,item_id)
);
REVOKE ALL ON intent_product_limits FROM PUBLIC;

-- Preserve previously sealed approvals at their exact approved quantities.
INSERT INTO intent_product_limits (intent_id,item_id,max_quantity)
SELECT c.intent_id,l.item_id,l.quantity FROM quote_approval_claims c
JOIN approved_quote_lines l ON l.purchase_id=c.purchase_id;

CREATE FUNCTION guard_intent_product_limits() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE target UUID;
BEGIN
  IF TG_OP <> 'INSERT' THEN
    RAISE EXCEPTION 'product limits are immutable';
  END IF;
  target := NEW.intent_id;
  PERFORM 1 FROM intents WHERE id=target FOR UPDATE;
  IF EXISTS (SELECT 1 FROM quote_approval_claims WHERE intent_id=target) THEN
    RAISE EXCEPTION 'approved intent product limits are sealed';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER intent_product_limits_immutable BEFORE INSERT OR UPDATE OR DELETE ON intent_product_limits
  FOR EACH ROW EXECUTE FUNCTION guard_intent_product_limits();

CREATE FUNCTION cart_respects_intent_products(target UUID, allowed_intent UUID) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
  SELECT EXISTS (SELECT 1 FROM approved_quote_lines WHERE purchase_id=target)
    AND NOT EXISTS (
      SELECT 1 FROM approved_quote_lines l LEFT JOIN intent_product_limits b
        ON b.intent_id=allowed_intent AND b.item_id=l.item_id
      WHERE l.purchase_id=target AND (b.item_id IS NULL OR l.quantity>b.max_quantity)
    );
$$;

CREATE FUNCTION verify_claimed_product_limits() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM 1 FROM intents WHERE id=NEW.intent_id FOR UPDATE;
  IF NOT cart_respects_intent_products(NEW.purchase_id,NEW.intent_id) THEN
    RAISE EXCEPTION 'quote exceeds approved intent product limits';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER quote_claim_product_limits BEFORE INSERT ON quote_approval_claims
  FOR EACH ROW EXECUTE FUNCTION verify_claimed_product_limits();
