CREATE TABLE IF NOT EXISTS reconciliation_jobs (
  id UUID PRIMARY KEY,
  evidence JSONB NOT NULL,
  status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'completed', 'failed')),
  result JSONB,
  error TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_reconciliation_jobs_queue
  ON reconciliation_jobs (created_at, id) WHERE status = 'queued';
