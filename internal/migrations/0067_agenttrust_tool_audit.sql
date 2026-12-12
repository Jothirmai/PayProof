CREATE TABLE at_model_runs (
    scope_id uuid NOT NULL,
    session_id uuid NOT NULL,
    id uuid NOT NULL,
    intent_id uuid NOT NULL,
    model_origin text NOT NULL CHECK (model_origin IN ('claude','local_fixture')),
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (scope_id,session_id,id),
    FOREIGN KEY (scope_id,session_id) REFERENCES at_sessions(scope_id,id),
    FOREIGN KEY (scope_id,intent_id) REFERENCES at_intent_snapshots(scope_id,id)
);

CREATE TABLE at_tool_audit (
    scope_id uuid NOT NULL,
    session_id uuid NOT NULL,
    run_id uuid NOT NULL,
    sequence bigint NOT NULL CHECK (sequence>0),
    call_id text NOT NULL,
    tool_name text NOT NULL,
    phase text NOT NULL CHECK (phase IN ('requested','completed')),
    status text NOT NULL,
    evidence_ref uuid,
    observed_at timestamptz NOT NULL,
    argument_digest bytea NOT NULL CHECK (octet_length(argument_digest)=32),
    previous_hash bytea NOT NULL CHECK (octet_length(previous_hash)=32),
    hash bytea NOT NULL CHECK (octet_length(hash)=32),
    PRIMARY KEY (scope_id,session_id,sequence),
    UNIQUE (scope_id,session_id,call_id,phase),
    FOREIGN KEY (scope_id,session_id,run_id) REFERENCES at_model_runs(scope_id,session_id,id)
);

CREATE TRIGGER at_model_runs_immutable BEFORE UPDATE OR DELETE ON at_model_runs
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
CREATE TRIGGER at_tool_audit_immutable BEFORE UPDATE OR DELETE ON at_tool_audit
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
