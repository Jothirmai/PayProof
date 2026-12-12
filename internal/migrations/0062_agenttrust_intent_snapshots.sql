ALTER TABLE at_sessions ADD UNIQUE (scope_id, id, controller_id);

CREATE TABLE at_catalog_merchants (
    scope_id uuid NOT NULL,
    merchant_id text NOT NULL,
    stripe_account_id text NOT NULL,
    currency text NOT NULL CHECK (currency = 'usd'),
    tax_minor bigint NOT NULL DEFAULT 0 CHECK (tax_minor >= 0),
    shipping_minor bigint NOT NULL DEFAULT 0 CHECK (shipping_minor >= 0),
    fees_minor bigint NOT NULL DEFAULT 0 CHECK (fees_minor >= 0),
    PRIMARY KEY (scope_id, merchant_id),
    FOREIGN KEY (merchant_id, stripe_account_id) REFERENCES trusted_merchants (merchant_id, stripe_account_id)
);

CREATE TABLE at_catalog_prices (
    scope_id uuid NOT NULL,
    merchant_id text NOT NULL,
    item_id text NOT NULL CHECK (length(item_id) BETWEEN 1 AND 64),
    unit_price_minor bigint NOT NULL CHECK (unit_price_minor > 0),
    PRIMARY KEY (scope_id, merchant_id, item_id),
    FOREIGN KEY (scope_id, merchant_id) REFERENCES at_catalog_merchants (scope_id, merchant_id)
);

CREATE TABLE at_intent_snapshots (
    scope_id uuid NOT NULL,
    id uuid NOT NULL,
    session_id uuid NOT NULL,
    controller_id uuid NOT NULL,
    create_key_digest bytea NOT NULL CHECK (octet_length(create_key_digest) = 32),
    request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
    terms_digest bytea NOT NULL CHECK (octet_length(terms_digest) = 32),
    terms jsonb NOT NULL CHECK (jsonb_typeof(terms) = 'object'),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (scope_id, id),
    UNIQUE (scope_id, controller_id, create_key_digest),
    FOREIGN KEY (scope_id, session_id, controller_id) REFERENCES at_sessions (scope_id, id, controller_id)
);

CREATE INDEX at_intent_snapshots_session ON at_intent_snapshots (scope_id, session_id);

CREATE TRIGGER at_intent_snapshots_immutable BEFORE UPDATE OR DELETE ON at_intent_snapshots
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
