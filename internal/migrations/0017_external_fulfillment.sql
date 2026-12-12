CREATE TABLE external_fulfillment_targets (
  purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id)
);
CREATE TABLE external_fulfillment_jobs (
  effect_key TEXT PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES external_fulfillment_targets(purchase_id),
  operation TEXT NOT NULL CHECK (operation IN ('grant','reverse')),
  state TEXT NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','completed','failed','suppressed')),
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  UNIQUE(purchase_id,operation)
);
REVOKE ALL ON external_fulfillment_targets,external_fulfillment_jobs FROM PUBLIC;
