CREATE TABLE IF NOT EXISTS payment_requests (
  request_key TEXT PRIMARY KEY,
  request_fingerprint TEXT NOT NULL,
  provider_payment_id TEXT,
  first_attempt_at TIMESTAMPTZ
);
