CREATE TABLE external_fulfillment_observations (
  id UUID PRIMARY KEY,
  effect_key TEXT NOT NULL REFERENCES external_fulfillment_jobs(effect_key),
  observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  status TEXT NOT NULL CHECK (status IN ('matched','needs_review','unresolved')),
  reason TEXT NOT NULL,
  destination_applied BOOLEAN,
  destination_active BOOLEAN,
  destination_reversed BOOLEAN
);
REVOKE ALL ON external_fulfillment_observations FROM PUBLIC;
