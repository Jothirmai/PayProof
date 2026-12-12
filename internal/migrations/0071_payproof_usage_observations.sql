ALTER TABLE at_principals DROP CONSTRAINT at_principals_role_check;
ALTER TABLE at_principals ADD CHECK (role IN ('controller','auditor','approver','billing_observer','delivery_observer'));

CREATE TABLE payproof_usage_observations (
    scope_id uuid NOT NULL,
    purchase_id uuid NOT NULL REFERENCES at_checkout_bindings(purchase_id),
    request_id uuid NOT NULL,
    principal_id uuid NOT NULL,
    plane text NOT NULL CHECK (plane IN ('billing','delivery')),
    units bigint NOT NULL CHECK (units>=0),
    observed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (scope_id,purchase_id,request_id,plane),
    FOREIGN KEY (scope_id,principal_id) REFERENCES at_principals(scope_id,id)
);

CREATE TRIGGER payproof_usage_observations_immutable BEFORE UPDATE OR DELETE ON payproof_usage_observations
  FOR EACH ROW EXECUTE FUNCTION reject_trusted_record_mutation();
