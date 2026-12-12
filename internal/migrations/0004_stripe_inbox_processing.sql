ALTER TABLE provider_events ADD COLUMN IF NOT EXISTS event_type TEXT;
ALTER TABLE provider_events ADD COLUMN IF NOT EXISTS payment_status TEXT;
ALTER TABLE provider_events ADD COLUMN IF NOT EXISTS amount_received_minor BIGINT;
ALTER TABLE provider_events ADD COLUMN IF NOT EXISTS currency CHAR(3);
