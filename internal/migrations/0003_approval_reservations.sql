CREATE TABLE IF NOT EXISTS approval_reservations (
  approval_id UUID PRIMARY KEY REFERENCES approvals(id),
  request_key TEXT NOT NULL UNIQUE,
  logical_purchase_id TEXT NOT NULL,
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
