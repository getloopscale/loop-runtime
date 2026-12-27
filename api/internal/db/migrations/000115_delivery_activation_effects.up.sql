-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The effects of a delivery deploy's activation outside its transaction (#1664).
--
-- The decision worker activates a deploy, and in that transaction it points the
-- environment target at the release and writes deploy.live and deploy.completed to the
-- build's event stream (sse_events), as the GitOps activation does. The deploy metrics and
-- the release activated callback cannot run in a transaction that may still roll back: the
-- same transaction records one row here, and a consumer on the background loops runs them
-- for each row and then deletes it. A row stands for an activation whose effects have not
-- run. The consumer claims a row for a lease (claimed_until) in a statement of its own, runs
-- the effects with no transaction open, since the callback calls GitHub, and deletes the row
-- only while the claim is still its own. A consumer that stops, or whose delete fails, leaves
-- the row to the next claim once the lease ends: an effect runs at least once.
--
-- sse_events itself is not the queue: the stream keeps no record of what a reader took, and
-- the pruner deletes its rows after a day whether they were read or not.

BEGIN;

CREATE TABLE delivery_activation_effects (
    environment_uid    UUID NOT NULL,
    operation_id       UUID NOT NULL,
    tenant_id          TEXT NOT NULL,
    project_id         TEXT NOT NULL,
    environment        TEXT NOT NULL,
    release_id         TEXT NOT NULL,
    build_id           TEXT NOT NULL,
    duration_seconds   INTEGER NOT NULL CHECK (duration_seconds >= 0),
    release_created_at TIMESTAMPTZ NOT NULL,
    activated_at       TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    -- Until when a consumer holds the row; none, or a past one, leaves it to the next claim.
    claimed_until      TIMESTAMPTZ,
    PRIMARY KEY (environment_uid, operation_id),
    FOREIGN KEY (environment_uid, operation_id) REFERENCES delivery_operations (environment_uid, operation_id)
        ON DELETE CASCADE
);

-- Only a deploy that succeeded has effects to run.
CREATE FUNCTION delivery_activation_effects_of_a_succeeded_deploy() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    PERFORM 1 FROM public.delivery_operations o
    WHERE o.environment_uid = NEW.environment_uid AND o.operation_id = NEW.operation_id
      AND o.tenant_id = NEW.tenant_id AND o.release_id = NEW.release_id
      AND o.operation_kind = 'deploy' AND o.state = 'succeeded';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % of environment % is no deploy of release % that succeeded, so it has no activation effects',
            NEW.operation_id, NEW.environment_uid, NEW.release_id USING ERRCODE = 'LD038';
    END IF;
    RETURN NEW;
END
$$;

REVOKE ALL ON FUNCTION delivery_activation_effects_of_a_succeeded_deploy() FROM PUBLIC;

CREATE TRIGGER delivery_activation_effects_of_a_succeeded_deploy BEFORE INSERT ON delivery_activation_effects
    FOR EACH ROW EXECUTE FUNCTION delivery_activation_effects_of_a_succeeded_deploy();

CREATE INDEX delivery_activation_effects_order ON delivery_activation_effects (activated_at, environment_uid, operation_id);

ALTER TABLE delivery_activation_effects ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_activation_effects FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_activation_effects_tenant_isolation ON delivery_activation_effects
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
-- The decision worker records the effects and the consumer runs them, both on the worker
-- pool, across tenants.
CREATE POLICY delivery_activation_effects_worker_cross_tenant ON delivery_activation_effects
    TO loop_runtime_worker USING (true) WITH CHECK (true);

-- The worker's rights are the ones below and no more: a default privilege of the schema would
-- otherwise give it UPDATE of every column, past the check the trigger runs on INSERT.
REVOKE ALL ON delivery_activation_effects FROM PUBLIC;
REVOKE ALL ON delivery_activation_effects FROM loop_runtime_worker;
GRANT SELECT, INSERT, DELETE ON delivery_activation_effects TO loop_runtime_worker;
-- A claim writes the lease and nothing else: the trigger that checks a row against its deploy
-- runs on INSERT only.
GRANT UPDATE (claimed_until) ON delivery_activation_effects TO loop_runtime_worker;
-- The request role and the console never touch the queue: a default privilege of the schema
-- would otherwise let a tenant's request delete its effects or write new ones.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_activation_effects FROM loop_runtime_api';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_activation_effects FROM loop_console';
    END IF;
END
$$;

COMMIT;
