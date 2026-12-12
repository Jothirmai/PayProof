CREATE FUNCTION guard_approved_merchant_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_TABLE_NAME = 'intents' THEN
    IF EXISTS (SELECT 1 FROM quote_approval_claims WHERE intent_id=OLD.id) THEN
      RAISE EXCEPTION 'approved intent merchant and account are immutable';
    END IF;
  ELSIF EXISTS (SELECT 1 FROM approved_quotes WHERE purchase_id=OLD.id) THEN
    RAISE EXCEPTION 'approved purchase intent is immutable';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER approved_intent_merchant_immutable
  BEFORE UPDATE OF merchant_id,stripe_account_id ON intents
  FOR EACH ROW WHEN (OLD.merchant_id IS DISTINCT FROM NEW.merchant_id OR OLD.stripe_account_id IS DISTINCT FROM NEW.stripe_account_id)
  EXECUTE FUNCTION guard_approved_merchant_identity();

CREATE TRIGGER approved_purchase_intent_immutable
  BEFORE UPDATE OF intent_id ON purchases
  FOR EACH ROW WHEN (OLD.intent_id IS DISTINCT FROM NEW.intent_id)
  EXECUTE FUNCTION guard_approved_merchant_identity();
