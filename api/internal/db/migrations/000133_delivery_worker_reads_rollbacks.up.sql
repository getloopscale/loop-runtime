-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The decision worker reads rollbacks across tenants (DeliveredRollbackRelease) in the
-- transaction that activates every operation that is no deploy: a rollback, a promote and a
-- change of configuration such as a scale. Migration 000123 gave loop_runtime_worker the
-- policy for that read (rollbacks_worker_cross_tenant) but not the privilege, so the
-- activation of any such operation failed with permission denied for table rollbacks, and
-- held the environment's outbox behind it. The writes stay on the request pool.

BEGIN;

GRANT SELECT ON rollbacks TO loop_runtime_worker;

COMMIT;
