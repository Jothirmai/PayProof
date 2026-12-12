CREATE TABLE at_session_payment_budgets (
    scope_id uuid NOT NULL,
    session_id uuid NOT NULL,
    approver_id uuid NOT NULL,
    currency text NOT NULL CHECK (currency ~ '^[a-z]{3}$'),
    maximum_minor bigint NOT NULL CHECK (maximum_minor > 0),
    approved_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (scope_id,session_id),
    FOREIGN KEY (scope_id,session_id) REFERENCES at_sessions(scope_id,id),
    FOREIGN KEY (scope_id,approver_id) REFERENCES at_principals(scope_id,id)
);

CREATE INDEX at_payment_decisions_session ON at_payment_decisions(scope_id,session_id) WHERE grant_id IS NOT NULL;

CREATE TRIGGER at_session_payment_budgets_immutable BEFORE UPDATE OR DELETE ON at_session_payment_budgets
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

-- Decisions remain immutable. Release capacity from a bound, processed,
-- signed cancellation or a closed grant whose request was never prepared.
-- A capture remains committed even if it is later refunded or disputed.
CREATE VIEW at_reservation_status AS
SELECT d.scope_id,d.grant_id,d.session_id,d.reserved_minor,i.terms->>'currency' AS currency,
  CASE WHEN c.purchase_id IS NOT NULL THEN 'consumed'
       WHEN p.state='canceled' AND EXISTS (
         SELECT 1 FROM provider_events e JOIN inbox x ON x.provider_event_id=e.id
         WHERE e.provider='stripe' AND e.verified_signature AND e.origin='stripe_sandbox'
           AND e.provider_payment_id=r.provider_payment_id AND e.stripe_account_id=i.terms->>'stripe_account_id'
           AND e.event_type='payment_intent.canceled' AND e.payment_status='canceled' AND x.processing_state='processed'
       ) THEN 'released'
       WHEN (r.request_key IS NULL OR r.creation_state='prepared') AND (
         clock_timestamp()>=d.expires_at OR s.terminal_state IS NOT NULL OR EXISTS (
           SELECT 1 FROM at_approval_revocations a WHERE a.scope_id=d.scope_id AND a.approval_id=d.approval_id
         )
       ) THEN 'released'
       ELSE 'reserved' END AS state
FROM at_payment_decisions d
JOIN at_intent_snapshots i ON i.scope_id=d.scope_id AND i.id=d.intent_id
JOIN at_sessions s ON s.scope_id=d.scope_id AND s.id=d.session_id
LEFT JOIN at_checkout_bindings b ON b.scope_id=d.scope_id AND b.grant_id=d.grant_id
LEFT JOIN payment_requests r ON r.request_key=b.request_key
LEFT JOIN purchases p ON p.id=b.purchase_id
LEFT JOIN single_use_capture_consumption c ON c.purchase_id=b.purchase_id
WHERE d.grant_id IS NOT NULL;
