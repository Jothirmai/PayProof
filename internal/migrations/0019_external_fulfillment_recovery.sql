ALTER TABLE external_fulfillment_jobs
  ADD COLUMN created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  ADD COLUMN recovery_deadline_at TIMESTAMPTZ NOT NULL DEFAULT (clock_timestamp() + interval '5 minutes'),
  ADD COLUMN destination_verified_at TIMESTAMPTZ,
  ADD COLUMN recovery_reason TEXT,
  ADD CONSTRAINT external_fulfillment_recovery_window CHECK (recovery_deadline_at >= created_at);

CREATE INDEX external_fulfillment_recovery_due ON external_fulfillment_jobs(next_attempt_at, effect_key)
  WHERE state IN ('queued','completed');
