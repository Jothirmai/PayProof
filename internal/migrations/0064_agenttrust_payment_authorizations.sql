ALTER TABLE at_approval_bindings ADD UNIQUE (scope_id, intent_id, id);
ALTER TABLE at_intent_snapshots ADD UNIQUE (scope_id, id, session_id, controller_id);

-- An allowed decision is also the single-use reservation. One immutable row
-- binds the grant, approval, purchase, exact amount and decision evidence.
CREATE TABLE at_payment_decisions (
    scope_id uuid NOT NULL,
    id uuid NOT NULL,
    intent_id uuid NOT NULL,
    session_id uuid NOT NULL,
    controller_id uuid NOT NULL,
    request_key_digest bytea NOT NULL CHECK (octet_length(request_key_digest) = 32),
    request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
    decision text NOT NULL CHECK (decision IN ('allow', 'deny', 'required_human_approval')),
    reason_code text NOT NULL CHECK (reason_code <> ''),
    policy_version text NOT NULL CHECK (policy_version <> ''),
    decided_at timestamptz NOT NULL,
    grant_id uuid,
    approval_id uuid,
    logical_purchase_id uuid,
    reserved_minor bigint,
    expires_at timestamptz,
    PRIMARY KEY (scope_id, id),
    UNIQUE (scope_id, controller_id, request_key_digest),
    UNIQUE (scope_id, grant_id),
    UNIQUE (scope_id, approval_id),
    UNIQUE (scope_id, logical_purchase_id),
    FOREIGN KEY (scope_id, intent_id, session_id, controller_id)
      REFERENCES at_intent_snapshots (scope_id, id, session_id, controller_id),
    FOREIGN KEY (scope_id, intent_id, approval_id)
      REFERENCES at_approval_bindings (scope_id, intent_id, id),
    CHECK (
        (decision = 'allow' AND reason_code = 'OK' AND grant_id IS NOT NULL
          AND approval_id IS NOT NULL AND logical_purchase_id IS NOT NULL
          AND reserved_minor IS NOT NULL AND reserved_minor > 0
          AND expires_at IS NOT NULL AND expires_at > decided_at)
        OR (decision <> 'allow' AND reason_code <> 'OK' AND grant_id IS NULL
          AND approval_id IS NULL AND logical_purchase_id IS NULL
          AND reserved_minor IS NULL AND expires_at IS NULL)
    )
);

CREATE INDEX at_payment_decisions_intent ON at_payment_decisions (scope_id, intent_id);

CREATE TRIGGER at_payment_decisions_immutable BEFORE UPDATE OR DELETE ON at_payment_decisions
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
