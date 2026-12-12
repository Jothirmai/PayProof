CREATE TABLE checkout_reconciliation_escalations (
    request_key TEXT PRIMARY KEY REFERENCES payment_requests(request_key),
    reason TEXT NOT NULL CHECK (reason IN ('wire_window_unverified','provider_read_failed','provider_binding_unverified','event_binding_unverified','provider_list_empty')),
    observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE TRIGGER checkout_reconciliation_escalation_immutable BEFORE UPDATE OR DELETE ON checkout_reconciliation_escalations
    FOR EACH ROW EXECUTE FUNCTION reject_payment_evidence_mutation();
REVOKE ALL ON checkout_reconciliation_escalations FROM PUBLIC;
