CREATE TABLE approved_payment_expiry (
  purchase_id UUID PRIMARY KEY REFERENCES approved_quotes(purchase_id),
  issued_at TIMESTAMPTZ NOT NULL,
  deadline_at TIMESTAMPTZ NOT NULL,
  evidence_basis TEXT NOT NULL CHECK (evidence_basis IN ('quote_at_claim','historical_quote'))
);
INSERT INTO approved_payment_expiry
SELECT q.purchase_id,q.approved_at,LEAST(q.expires_at,i.expires_at),'historical_quote'
FROM approved_quotes q JOIN purchases p ON p.id=q.purchase_id JOIN intents i ON i.id=p.intent_id
JOIN quote_approval_claims c ON c.purchase_id=q.purchase_id;
CREATE FUNCTION record_approved_payment_expiry() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO approved_payment_expiry
  SELECT q.purchase_id,q.approved_at,LEAST(q.expires_at,i.expires_at),'quote_at_claim'
  FROM approved_quotes q JOIN intents i ON i.id=NEW.intent_id WHERE q.purchase_id=NEW.purchase_id;
  RETURN NEW;
END;
$$;
CREATE TRIGGER approval_claim_expiry AFTER INSERT ON quote_approval_claims
  FOR EACH ROW EXECUTE FUNCTION record_approved_payment_expiry();
CREATE TRIGGER approved_payment_expiry_immutable BEFORE UPDATE OR DELETE ON approved_payment_expiry
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

-- Independent journal: a send can outlive the transaction locking the purchase.
-- Deliberately no foreign key that would wait on that transaction's row locks.
CREATE TABLE payment_dispatch_expiry_journal (
  attempt_id UUID NOT NULL,
  phase TEXT NOT NULL CHECK (phase IN ('authorized','transport_gate','request_written','blocked','provider_confirmed','outcome_uncertain')),
  purchase_id UUID NOT NULL,
  operation TEXT NOT NULL CHECK (operation IN ('confirm','capture')),
  payment_id TEXT NOT NULL,
  stripe_account_id TEXT NOT NULL,
  request_key TEXT NOT NULL,
  approval_issued_at TIMESTAMPTZ NOT NULL,
  deadline_at TIMESTAMPTZ NOT NULL,
  decision_at TIMESTAMPTZ NOT NULL,
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (attempt_id,phase)
);
CREATE INDEX payment_dispatch_expiry_journal_request ON payment_dispatch_expiry_journal(request_key);
CREATE TRIGGER payment_dispatch_expiry_journal_immutable BEFORE UPDATE OR DELETE ON payment_dispatch_expiry_journal
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
REVOKE ALL ON approved_payment_expiry,payment_dispatch_expiry_journal FROM PUBLIC;
