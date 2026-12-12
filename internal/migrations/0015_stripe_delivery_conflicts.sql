CREATE TABLE stripe_delivery_conflicts (
  provider_event_id UUID NOT NULL REFERENCES provider_events(id),
  received_digest BYTEA NOT NULL,
  first_seen TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (provider_event_id,received_digest)
);
REVOKE ALL ON stripe_delivery_conflicts FROM PUBLIC;
