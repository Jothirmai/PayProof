ALTER TABLE provider_events ADD COLUMN IF NOT EXISTS provider_object_id TEXT;
ALTER TABLE provider_events ADD COLUMN IF NOT EXISTS object_amount_minor BIGINT;
ALTER TABLE payment_attempts ADD COLUMN IF NOT EXISTS refunded_minor BIGINT NOT NULL DEFAULT 0
  CHECK (refunded_minor >= 0 AND refunded_minor <= amount_minor);
CREATE TABLE IF NOT EXISTS stripe_refunds (
  provider_refund_id TEXT PRIMARY KEY,
  payment_attempt_id UUID NOT NULL REFERENCES payment_attempts(id),
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
  currency CHAR(3) NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('pending', 'succeeded', 'failed', 'canceled'))
);
