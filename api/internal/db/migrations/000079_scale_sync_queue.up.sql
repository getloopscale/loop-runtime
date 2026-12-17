-- A scale that waits for a running ArgoCD operation (#686).
--
-- The scale API saves the config, pushes the manifests to the tenant's GitOps
-- repository and syncs the environment's Application. ArgoCD refuses the sync
-- while another operation of the same Application runs, and the Application
-- has no automated sync, so without a second sync the pushed manifests never
-- reach the cell. When the running operation outlasts the API's short wait, the
-- environment is queued here, and the scale sync loop, on the leader, syncs it
-- once the operation ends. One row per environment: a second scale while one
-- waits refreshes requested_at, and one sync carries both.
--
-- The request pool inserts under the tenant's policy; the loop reads, updates
-- and deletes across tenants as loop_runtime_worker.

BEGIN;

CREATE TABLE IF NOT EXISTS scale_sync_queue (
    tenant_id       TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    project_id      TEXT NOT NULL,
    environment     TEXT NOT NULL,
    requested_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    attempts        INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, project_id, environment)
);

-- The loop takes the rows that are due, oldest first.
CREATE INDEX IF NOT EXISTS idx_scale_sync_queue_due
    ON scale_sync_queue (next_attempt_at);

ALTER TABLE scale_sync_queue ENABLE ROW LEVEL SECURITY;
ALTER TABLE scale_sync_queue FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS scale_sync_queue_tenant_isolation ON scale_sync_queue;
CREATE POLICY scale_sync_queue_tenant_isolation ON scale_sync_queue
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'DROP POLICY IF EXISTS scale_sync_queue_worker_cross_tenant ON scale_sync_queue';
        EXECUTE 'CREATE POLICY scale_sync_queue_worker_cross_tenant ON scale_sync_queue '
             || 'TO loop_runtime_worker USING (true) WITH CHECK (true)';
    END IF;
END
$$;
GRANT SELECT, INSERT, UPDATE, DELETE ON scale_sync_queue TO loop_runtime_worker;

COMMIT;
