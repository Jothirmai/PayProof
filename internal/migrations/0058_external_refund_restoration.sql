ALTER TABLE external_fulfillment_jobs DROP CONSTRAINT external_fulfillment_jobs_operation_check;
ALTER TABLE external_fulfillment_jobs ADD CHECK (operation IN ('grant','reverse','restore','revoke_restored'));
