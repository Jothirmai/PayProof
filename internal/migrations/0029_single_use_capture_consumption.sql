CREATE TABLE single_use_capture_consumption (
  intent_id UUID PRIMARY KEY REFERENCES quote_approval_claims(intent_id),
  purchase_id UUID NOT NULL UNIQUE REFERENCES approved_quotes(purchase_id),
  stripe_account_id TEXT NOT NULL CHECK (stripe_account_id <> ''),
  payment_id TEXT NOT NULL CHECK (payment_id <> ''),
  charge_id TEXT NOT NULL CHECK (charge_id <> ''),
  capture_request_key TEXT NOT NULL UNIQUE REFERENCES approved_payment_dispatches(request_key),
  amount_minor BIGINT NOT NULL CHECK (amount_minor > 0),
  currency CHAR(3) NOT NULL,
  provider_event_id UUID NOT NULL REFERENCES provider_events(id),
  consumed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  UNIQUE (stripe_account_id,payment_id),
  UNIQUE (stripe_account_id,charge_id)
);

INSERT INTO single_use_capture_consumption
  (intent_id,purchase_id,stripe_account_id,payment_id,charge_id,capture_request_key,amount_minor,currency,provider_event_id,consumed_at)
SELECT c.intent_id,c.purchase_id,q.stripe_account_id,a.provider_payment_id,a.stripe_charge_id,
       d.request_key,d.amount_minor,q.currency,e.id,l.effective_at
FROM quote_approval_claims c JOIN approved_quotes q ON q.purchase_id=c.purchase_id
JOIN intents i ON i.id=c.intent_id AND i.merchant_id=q.merchant_id AND i.stripe_account_id=q.stripe_account_id AND i.currency=q.currency
JOIN trusted_merchants m ON m.merchant_id=q.merchant_id AND m.stripe_account_id=q.stripe_account_id
JOIN payment_attempts a ON a.purchase_id=c.purchase_id AND a.provider='stripe' AND a.idempotency_key=q.request_key
 AND a.amount_minor=q.amount_minor AND a.currency=q.currency
JOIN payment_requests r ON r.request_key=q.request_key AND r.provider_payment_id=a.provider_payment_id
JOIN approved_payment_dispatches d ON d.purchase_id=c.purchase_id AND d.operation='capture'
 AND d.payment_id=a.provider_payment_id AND d.quote_fingerprint=q.request_fingerprint
 AND d.amount_minor<=q.amount_minor
JOIN ledger_entries l ON l.purchase_id=c.purchase_id AND l.source='stripe' AND l.entry_type='capture'
 AND l.source_ref=d.payment_id AND l.amount_minor=d.amount_minor AND l.currency=q.currency
JOIN LATERAL (
  SELECT v.id FROM provider_events v JOIN inbox x ON x.provider_event_id=v.id
  LEFT JOIN stripe_capture_recoveries rr ON rr.provider_event_id=v.id AND rr.purchase_id=c.purchase_id
  WHERE v.provider='stripe' AND v.origin='stripe_sandbox' AND v.verified_signature
    AND v.event_type='payment_intent.succeeded' AND v.payment_status='succeeded'
    AND v.provider_payment_id=a.provider_payment_id AND v.stripe_charge_id=a.stripe_charge_id
    AND v.amount_received_minor=d.amount_minor AND v.currency=q.currency
    AND ((v.stripe_account_id=q.stripe_account_id AND x.processing_state='processed') OR
      (rr.account_id=q.stripe_account_id AND rr.payment_id=d.payment_id AND rr.charge_id=a.stripe_charge_id
       AND rr.amount_minor=d.amount_minor AND rr.currency=q.currency))
    AND NOT EXISTS (SELECT 1 FROM stripe_delivery_conflicts cf WHERE cf.provider_event_id=v.id)
  ORDER BY v.received_at,v.id LIMIT 1
) e ON true
WHERE a.state='succeeded' AND COALESCE(a.stripe_charge_id,'')<>''
  AND (SELECT count(*) FROM ledger_entries z WHERE z.purchase_id=c.purchase_id AND z.entry_type='capture')=1
  AND (SELECT count(*) FROM payment_attempts z WHERE z.purchase_id=c.purchase_id AND z.state='succeeded')=1
  AND (SELECT count(*) FROM payment_attempts z WHERE z.provider='stripe' AND z.stripe_charge_id=a.stripe_charge_id)=1;

CREATE VIEW single_use_capture_unverified AS
SELECT c.intent_id,c.purchase_id
FROM quote_approval_claims c
WHERE NOT EXISTS (SELECT 1 FROM single_use_capture_consumption s WHERE s.intent_id=c.intent_id)
AND (EXISTS (SELECT 1 FROM payment_attempts a WHERE a.purchase_id=c.purchase_id AND a.state='succeeded')
 OR EXISTS (SELECT 1 FROM ledger_entries l WHERE l.purchase_id=c.purchase_id AND l.entry_type='capture'));

CREATE TRIGGER single_use_capture_consumption_immutable BEFORE UPDATE OR DELETE ON single_use_capture_consumption
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
CREATE FUNCTION guard_managed_payment_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_TABLE_NAME='payment_requests' THEN
    IF NOT EXISTS (SELECT 1 FROM approved_quotes WHERE request_key=OLD.request_key) THEN
      IF TG_OP='DELETE' THEN RETURN OLD; END IF;
      RETURN NEW;
    END IF;
    IF TG_OP='DELETE' OR OLD.request_key IS DISTINCT FROM NEW.request_key
      OR OLD.request_fingerprint IS DISTINCT FROM NEW.request_fingerprint
      OR OLD.first_attempt_at IS DISTINCT FROM NEW.first_attempt_at
      OR (OLD.provider_payment_id IS NOT NULL AND OLD.provider_payment_id IS DISTINCT FROM NEW.provider_payment_id) THEN
      RAISE EXCEPTION 'managed payment request binding is immutable';
    END IF;
  ELSIF EXISTS (SELECT 1 FROM approved_quotes WHERE purchase_id=OLD.purchase_id) THEN
    IF TG_OP='DELETE' OR OLD.purchase_id IS DISTINCT FROM NEW.purchase_id
      OR OLD.provider IS DISTINCT FROM NEW.provider OR OLD.idempotency_key IS DISTINCT FROM NEW.idempotency_key
      OR OLD.provider_payment_id IS DISTINCT FROM NEW.provider_payment_id THEN
      RAISE EXCEPTION 'managed payment attempt binding is immutable';
    END IF;
  END IF;
  IF TG_OP='DELETE' THEN RETURN OLD; END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER managed_payment_request_binding BEFORE UPDATE OR DELETE ON payment_requests
  FOR EACH ROW EXECUTE FUNCTION guard_managed_payment_identity();
CREATE TRIGGER managed_payment_attempt_binding BEFORE UPDATE OR DELETE ON payment_attempts
  FOR EACH ROW EXECUTE FUNCTION guard_managed_payment_identity();
REVOKE ALL ON single_use_capture_consumption,single_use_capture_unverified FROM PUBLIC;
