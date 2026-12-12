ALTER TABLE provider_events ADD COLUMN duplicate_deliveries BIGINT NOT NULL DEFAULT 0 CHECK (duplicate_deliveries >= 0);
