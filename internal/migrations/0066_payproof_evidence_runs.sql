CREATE TABLE payproof_reconciliation_runs (
    scope_id uuid NOT NULL,
    id uuid PRIMARY KEY,
    purchase_id uuid NOT NULL REFERENCES at_checkout_bindings(purchase_id),
    principal_id uuid NOT NULL,
    request_key_digest bytea NOT NULL CHECK (octet_length(request_key_digest)=32),
    as_of timestamptz NOT NULL,
    snapshot jsonb NOT NULL,
    provenance jsonb NOT NULL,
    report jsonb NOT NULL,
    UNIQUE (scope_id,id),
    UNIQUE (scope_id,principal_id,request_key_digest),
    FOREIGN KEY (scope_id,principal_id) REFERENCES at_principals(scope_id,id)
);

CREATE TABLE payproof_reconciliation_findings (
    scope_id uuid NOT NULL,
    id uuid PRIMARY KEY,
    run_id uuid NOT NULL,
    rule_id text NOT NULL CHECK (rule_id ~ '^REC-(0[1-9]|10)$'),
    finding jsonb NOT NULL,
    UNIQUE (scope_id,run_id,rule_id),
    FOREIGN KEY (scope_id,run_id) REFERENCES payproof_reconciliation_runs(scope_id,id)
);

CREATE TABLE payproof_verification_runs (
    scope_id uuid NOT NULL,
    id uuid PRIMARY KEY,
    principal_id uuid NOT NULL,
    request_key_digest bytea NOT NULL CHECK (octet_length(request_key_digest)=32),
    request_digest bytea NOT NULL CHECK (octet_length(request_digest)=32),
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    result jsonb NOT NULL,
    UNIQUE (scope_id,principal_id,request_key_digest),
    FOREIGN KEY (scope_id,principal_id) REFERENCES at_principals(scope_id,id)
);

CREATE TRIGGER payproof_reconciliation_runs_immutable BEFORE UPDATE OR DELETE ON payproof_reconciliation_runs
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
CREATE TRIGGER payproof_reconciliation_findings_immutable BEFORE UPDATE OR DELETE ON payproof_reconciliation_findings
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
CREATE TRIGGER payproof_verification_runs_immutable BEFORE UPDATE OR DELETE ON payproof_verification_runs
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
