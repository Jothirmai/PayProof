CREATE TABLE reusable_payment_grants (
  id UUID PRIMARY KEY,
  merchant_id TEXT NOT NULL REFERENCES trusted_merchants(merchant_id),
  stripe_account_id TEXT NOT NULL,
  currency TEXT NOT NULL CHECK (currency ~ '^[a-z]{3}$'),
  ceiling_minor BIGINT NOT NULL CHECK (ceiling_minor > 0),
  expires_at TIMESTAMPTZ NOT NULL,
  reserved_minor BIGINT NOT NULL DEFAULT 0 CHECK (reserved_minor >= 0),
  committed_minor BIGINT NOT NULL DEFAULT 0 CHECK (committed_minor >= 0),
  CHECK (reserved_minor <= ceiling_minor - committed_minor)
);
CREATE TABLE reusable_grant_allocations (
  purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
  grant_id UUID NOT NULL REFERENCES reusable_payment_grants(id),
  approved_minor BIGINT NOT NULL CHECK (approved_minor > 0),
  captured_minor BIGINT CHECK (captured_minor > 0 AND captured_minor <= approved_minor)
);
CREATE INDEX reusable_grant_allocations_grant ON reusable_grant_allocations(grant_id);
REVOKE ALL ON reusable_payment_grants,reusable_grant_allocations FROM PUBLIC;
