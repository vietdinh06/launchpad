-- Lease-based job ownership so work abandoned by a crashed worker is reclaimed.
ALTER TABLE deployment_jobs
    ADD COLUMN IF NOT EXISTS attempts INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS claimed_by TEXT,
    ADD COLUMN IF NOT EXISTS lease_expires_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_jobs_running_lease
ON deployment_jobs(lease_expires_at)
WHERE status = 'running';
