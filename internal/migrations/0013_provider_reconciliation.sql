CREATE TABLE provider_ledger_observations (
  id UUID PRIMARY KEY,
  purchase_id UUID NOT NULL REFERENCES purchases(id),
  observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  status TEXT NOT NULL CHECK (status IN ('matched','needs_review','unresolved')),
  reason TEXT NOT NULL,
  provider_net_minor BIGINT,
  local_net_minor BIGINT NOT NULL
);
REVOKE ALL ON provider_ledger_observations FROM PUBLIC;

-- An authenticated, correlated dispute awaiting processing must also hold access.
CREATE OR REPLACE VIEW active_local_entitlements AS
SELECT e.* FROM local_entitlements e
WHERE e.reversed_at IS NULL AND e.reversed_quantity < e.quantity AND NOT EXISTS (
  SELECT 1 FROM stripe_disputes d JOIN payment_attempts a ON a.id=d.payment_attempt_id
  WHERE a.purchase_id=e.purchase_id AND d.status NOT IN ('won','warning_closed','prevented')
) AND NOT EXISTS (
  SELECT 1 FROM payment_attempts a
  JOIN approved_quotes q ON q.purchase_id=a.purchase_id
  JOIN provider_events event ON event.provider_payment_id=a.provider_payment_id
  JOIN inbox i ON i.provider_event_id=event.id
  WHERE a.purchase_id=e.purchase_id AND a.provider='stripe' AND event.provider='stripe'
    AND event.origin='stripe_sandbox' AND event.verified_signature
    AND event.stripe_charge_id=a.stripe_charge_id AND event.stripe_account_id=q.stripe_account_id
    AND event.currency=q.currency AND event.event_type LIKE 'charge.dispute.%'
    AND i.processing_state IN ('queued','awaiting_capture')
);
