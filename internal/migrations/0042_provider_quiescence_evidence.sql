ALTER TABLE provider_ledger_observations
  ADD COLUMN quiescence_status TEXT NOT NULL DEFAULT 'unobserved'
    CHECK (quiescence_status IN ('unobserved','pending','conflict','verified')),
  ADD COLUMN quiescence_reason TEXT,
  ADD COLUMN settlement_evidence JSONB;
