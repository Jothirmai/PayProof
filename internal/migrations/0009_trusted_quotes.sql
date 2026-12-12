CREATE TABLE trusted_merchants (
  merchant_id TEXT PRIMARY KEY CHECK (merchant_id <> ''),
  stripe_account_id TEXT NOT NULL UNIQUE CHECK (stripe_account_id ~ '^acct_[A-Za-z0-9]+$'),
  provisioned_by NAME NOT NULL DEFAULT session_user,
  provisioned_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (merchant_id, stripe_account_id)
);

CREATE TABLE approved_quotes (
  purchase_id UUID PRIMARY KEY REFERENCES purchases(id),
  merchant_id TEXT NOT NULL,
  stripe_account_id TEXT NOT NULL,
  item_id TEXT NOT NULL CHECK (item_id <> ''),
  quantity BIGINT NOT NULL CHECK (quantity > 0),
  unit_price_minor BIGINT NOT NULL CHECK (unit_price_minor > 0),
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0 AND amount_minor = quantity * unit_price_minor),
  currency CHAR(3) NOT NULL CHECK (currency ~ '^[a-z]{3}$'),
  approved_by NAME NOT NULL DEFAULT session_user,
  approved_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at > approved_at),
  request_key TEXT NOT NULL UNIQUE CHECK (length(request_key) BETWEEN 1 AND 255),
  request_fingerprint TEXT NOT NULL CHECK (request_fingerprint ~ '^[a-f0-9]{64}$'),
  FOREIGN KEY (merchant_id, stripe_account_id) REFERENCES trusted_merchants(merchant_id, stripe_account_id)
);

CREATE FUNCTION reject_trusted_record_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'trusted records are immutable';
END;
$$;
CREATE TRIGGER trusted_merchants_immutable BEFORE UPDATE OR DELETE ON trusted_merchants
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
CREATE TRIGGER approved_quotes_immutable BEFORE UPDATE OR DELETE ON approved_quotes
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

REVOKE ALL ON trusted_merchants, approved_quotes FROM PUBLIC;
