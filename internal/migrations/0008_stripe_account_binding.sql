ALTER TABLE intents ADD COLUMN IF NOT EXISTS stripe_account_id TEXT;
ALTER TABLE provider_events ADD COLUMN IF NOT EXISTS stripe_account_id TEXT;

-- Duplicate historical bindings require operator review. Never pick a winner.
CREATE UNIQUE INDEX IF NOT EXISTS idx_payment_attempts_stripe_object
  ON payment_attempts (provider_payment_id)
  WHERE provider = 'stripe' AND provider_payment_id IS NOT NULL;
