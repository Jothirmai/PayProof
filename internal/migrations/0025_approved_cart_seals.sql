CREATE TABLE approved_cart_seals (
  purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
  cart_hash BYTEA NOT NULL CHECK (octet_length(cart_hash)=32)
);

CREATE FUNCTION approved_cart_hash(target UUID) RETURNS BYTEA LANGUAGE sql STABLE AS $$
  SELECT sha256(convert_to(jsonb_build_array(
    'intentguard-priced-cart-v1',q.purchase_id,q.merchant_id,q.stripe_account_id,q.currency,
    q.amount_minor,q.tax_minor,q.shipping_minor,q.fees_minor,q.quantity,q.item_id,q.unit_price_minor,
    jsonb_agg(jsonb_build_array(l.item_id,l.quantity,l.unit_price_minor) ORDER BY l.item_id COLLATE "C")
  )::text,'UTF8'))
  FROM approved_quotes q JOIN approved_quote_lines l USING (purchase_id)
  WHERE q.purchase_id=target GROUP BY q.purchase_id;
$$;

INSERT INTO approved_cart_seals (purchase_id,cart_hash)
SELECT purchase_id,approved_cart_hash(purchase_id) FROM quote_approval_claims;

CREATE FUNCTION seal_claimed_cart() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO approved_cart_seals (purchase_id,cart_hash)
  VALUES (NEW.purchase_id,approved_cart_hash(NEW.purchase_id));
  RETURN NEW;
END;
$$;

CREATE TRIGGER seal_approved_cart AFTER INSERT ON quote_approval_claims
  FOR EACH ROW EXECUTE FUNCTION seal_claimed_cart();
CREATE TRIGGER approved_cart_seal_immutable BEFORE UPDATE OR DELETE ON approved_cart_seals
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
REVOKE ALL ON approved_cart_seals FROM PUBLIC;

CREATE FUNCTION approved_cart_is_valid(target UUID) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
  SELECT EXISTS (
    SELECT 1 FROM approved_cart_seals s JOIN approved_quotes q USING (purchase_id)
    JOIN approved_quote_lines l USING (purchase_id)
    WHERE s.purchase_id=target AND s.cart_hash=approved_cart_hash(target)
    GROUP BY q.purchase_id
    HAVING sum(l.quantity)=q.quantity AND
      sum(l.quantity::numeric*l.unit_price_minor)+q.tax_minor+q.shipping_minor+q.fees_minor=q.amount_minor
  );
$$;
