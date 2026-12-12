ALTER TABLE at_principals DROP CONSTRAINT at_principals_role_check;
ALTER TABLE at_principals ADD CHECK (role IN ('controller', 'auditor', 'approver'));

ALTER TABLE at_intent_snapshots ADD UNIQUE (scope_id, id, terms_digest, expires_at);

CREATE TABLE at_approval_bindings (
    scope_id uuid NOT NULL,
    id uuid NOT NULL,
    intent_id uuid NOT NULL,
    approver_id uuid NOT NULL,
    terms_digest bytea NOT NULL,
    create_key_digest bytea NOT NULL CHECK (octet_length(create_key_digest) = 32),
    granted_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL CHECK (expires_at > granted_at),
    PRIMARY KEY (scope_id, id),
    UNIQUE (scope_id, intent_id),
    UNIQUE (scope_id, approver_id, create_key_digest),
    FOREIGN KEY (scope_id, intent_id, terms_digest, expires_at)
        REFERENCES at_intent_snapshots (scope_id, id, terms_digest, expires_at),
    FOREIGN KEY (scope_id, approver_id) REFERENCES at_principals (scope_id, id)
);

CREATE TABLE at_approval_revocations (
    scope_id uuid NOT NULL,
    approval_id uuid NOT NULL,
    revoked_by uuid NOT NULL,
    revoked_at timestamptz NOT NULL,
    PRIMARY KEY (scope_id, approval_id),
    FOREIGN KEY (scope_id, approval_id) REFERENCES at_approval_bindings (scope_id, id),
    FOREIGN KEY (scope_id, revoked_by) REFERENCES at_principals (scope_id, id)
);

CREATE TRIGGER at_approval_bindings_immutable BEFORE UPDATE OR DELETE ON at_approval_bindings
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
CREATE TRIGGER at_approval_revocations_immutable BEFORE UPDATE OR DELETE ON at_approval_revocations
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
