CREATE TABLE payproof_execution_requests (
    scope_id uuid NOT NULL,
    controller_id uuid NOT NULL,
    request_key_digest bytea NOT NULL CHECK (octet_length(request_key_digest)=32),
    grant_id uuid NOT NULL,
    operation text NOT NULL CHECK (operation IN ('create','confirm','capture')),
    requested_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (scope_id,controller_id,request_key_digest),
    FOREIGN KEY (scope_id,controller_id) REFERENCES at_principals(scope_id,id),
    FOREIGN KEY (scope_id,grant_id) REFERENCES at_payment_decisions(scope_id,grant_id)
);

CREATE TRIGGER payproof_execution_requests_immutable BEFORE UPDATE OR DELETE ON payproof_execution_requests
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
