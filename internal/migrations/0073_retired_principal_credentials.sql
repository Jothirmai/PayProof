CREATE TABLE at_retired_principal_credentials (
    token_digest bytea PRIMARY KEY CHECK (octet_length(token_digest) = 32),
    scope_id uuid NOT NULL,
    principal_id uuid NOT NULL,
    retired_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    FOREIGN KEY (scope_id, principal_id) REFERENCES at_principals(scope_id, id)
);

CREATE TRIGGER at_retired_principal_credentials_immutable BEFORE UPDATE OR DELETE ON at_retired_principal_credentials
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();

CREATE FUNCTION check_payproof_principal_credential() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE
    new_lock bigint := hashtextextended('payproof.credential/' || encode(NEW.token_digest, 'hex'), 0);
    old_lock bigint;
BEGIN
    IF TG_OP='UPDATE' THEN
      IF OLD.token_digest=NEW.token_digest THEN RETURN NEW; END IF;
      old_lock := hashtextextended('payproof.credential/' || encode(OLD.token_digest, 'hex'), 0);
      PERFORM pg_advisory_xact_lock(least(old_lock, new_lock));
      IF old_lock<>new_lock THEN
        PERFORM pg_advisory_xact_lock(greatest(old_lock, new_lock));
      END IF;
      INSERT INTO at_retired_principal_credentials(token_digest, scope_id, principal_id)
      VALUES (OLD.token_digest, OLD.scope_id, OLD.id);
    ELSE
      PERFORM pg_advisory_xact_lock(new_lock);
    END IF;
    IF EXISTS(SELECT 1 FROM at_retired_principal_credentials WHERE token_digest=NEW.token_digest) THEN
      RAISE EXCEPTION 'retired developer credential cannot be reissued';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER check_payproof_principal_credential BEFORE INSERT OR UPDATE OF token_digest ON at_principals
  FOR EACH ROW EXECUTE FUNCTION check_payproof_principal_credential();

DO $$ BEGIN
  EXECUTE format('ALTER FUNCTION %I.check_payproof_principal_credential() SET search_path TO pg_catalog,%I,pg_temp', current_schema(), current_schema());
END $$;
