ALTER TABLE payment_dispatch_expiry_journal ADD COLUMN transport_provenance JSONB;
ALTER TABLE payment_dispatch_expiry_journal ADD CONSTRAINT transport_provenance_phase
    CHECK (transport_provenance IS NULL OR (phase='transport_gate' AND jsonb_typeof(transport_provenance)='object'));
