-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Grants loop_runtime_worker SELECT on platform_events (#886).
--
-- Release activation and the deploy.failed emit append to the outbox on the cross-tenant
-- pool, as loop_runtime_worker. Until 000083 the append was a plain INSERT into
-- deploy_events, and 000068 granted the role INSERT alone. 000083 renamed the table and
-- made the append InsertPlatformEvent, which reads back the new id with RETURNING so that
-- a duplicate (source, idempotency_key) is told apart from an error. PostgreSQL requires
-- SELECT on a column that RETURNING names, so every activation on staging failed with
-- "permission denied for table platform_events" and no release became active.
--
-- The role already crosses tenants on this table (policy platform_events_worker_cross_tenant).
-- worker_role_grants_test.go derives the grant from the query.

GRANT SELECT ON platform_events TO loop_runtime_worker;
