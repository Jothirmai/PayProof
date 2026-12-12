CREATE TABLE sandbox_inventory (
  merchant_id TEXT NOT NULL REFERENCES trusted_merchants(merchant_id),
  item_id TEXT NOT NULL,
  available BIGINT NOT NULL CHECK (available >= 0),
  PRIMARY KEY (merchant_id, item_id)
);
CREATE TABLE inventory_reservations (
  purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
  quantity BIGINT NOT NULL CHECK (quantity > 0),
  status TEXT NOT NULL CHECK (status IN ('held','released','consumed')),
  expires_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE local_entitlements (
  purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
  granted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  reversed_at TIMESTAMPTZ
);
CREATE TABLE approved_payment_dispatches (
  purchase_id UUID NOT NULL REFERENCES approved_quotes(purchase_id),
  operation TEXT NOT NULL CHECK (operation IN ('confirm','capture')),
  payment_id TEXT NOT NULL,
  quote_fingerprint TEXT NOT NULL,
  request_key TEXT NOT NULL UNIQUE,
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
  dispatched_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (purchase_id, operation)
);
REVOKE ALL ON sandbox_inventory, inventory_reservations, local_entitlements, approved_payment_dispatches FROM PUBLIC;
