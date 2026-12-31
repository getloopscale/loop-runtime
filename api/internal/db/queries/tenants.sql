-- queries/tenants.sql — sqlc query definitions for the tenant lifecycle
-- domain.
--
-- T1.4 of plan 2026-05-29-sqlc-migration-plan v1.3 (Phase
-- 1 pilot — multi-tenant SoT + soft-delete lifecycle + admin bulk
-- eviction). Covers BOTH legacy stores: PostgresTenantStore (admin
-- bulk operations) AND PostgresTenantDeletionStore (soft-delete
-- lifecycle per MEET-052).
--
-- Per ADR-1 D2 (pgx/v5) + D3 (emit_methods_with_db_argument) + D6
-- (schema=schema.gen.sql) + EC-3 (snake_case JSON tags via sqlc.yaml).
--
-- All ADMIN queries (ListTenantIDsByPattern + 8-step FK-ordered
-- eviction) are tenantpredicate:exempt by design — the caller is
-- already authenticated as an operator and needs to read/write across
-- tenants. LOOP_RUNTIME_ADMIN_API gate at the HTTP layer enforces the operator
-- authentication.
--
-- DELETION-LIFECYCLE queries (RequestDeletion, CancelDeletion,
-- GetPendingDeletion, WriteTombstone) are KEYED by tenant_id —
-- tenants_pending_deletion + tenant_tombstones tables are in the
-- TenantOwnedTables allowlist (extended in T1.4 of this plan).

-- =========================================================================
-- ADMIN BULK OPERATIONS (PostgresTenantStore)
-- =========================================================================

-- tenantpredicate:exempt
-- name: ListTenantIDsByPattern :many
-- Returns tenant IDs matching a SQL LIKE pattern, ordered ASC for
-- determinism. LIMITED to 10_000 rows to prevent pathological patterns
-- from materializing the entire tenants table. Caller validates the
-- pattern (rejects dangerous free-text like '%') BEFORE invoking. The
-- ESCAPE '\' clause allows literal _/% characters when needed.
--
-- The `::text` cast on the param forces sqlc to emit `string` (not
-- `[]byte`) — without it sqlc infers bytea from the LIKE+ESCAPE shape.
SELECT id FROM tenants
WHERE id LIKE $1::text ESCAPE '\'
ORDER BY id ASC
LIMIT 10000;

-- tenantpredicate:exempt
-- name: AdminEvictEnvironmentTargets :execrows
-- Step 1 of 8 — FK-safe bulk eviction. Removes environment_targets for
-- the supplied tenant IDs (legacy pattern: `= ANY($1::text[])`).
DELETE FROM environment_targets
WHERE tenant_id = ANY($1::text[]);

-- tenantpredicate:exempt
-- name: AdminEvictReleases :execrows
-- Step 2 of 8 — releases reference builds (NOT tenants directly); use
-- sub-SELECT against builds.
DELETE FROM releases
WHERE build_id IN (SELECT id FROM builds WHERE tenant_id = ANY($1::text[]));

-- tenantpredicate:exempt
-- name: AdminEvictBuilds :execrows
-- Step 4 of 8 — builds directly tenant-owned.
DELETE FROM builds
WHERE tenant_id = ANY($1::text[]);

-- tenantpredicate:exempt
-- name: AdminEvictProjects :execrows
-- Step 5 of 8 — projects directly tenant-owned.
DELETE FROM projects
WHERE tenant_id = ANY($1::text[]);

-- tenantpredicate:exempt
-- name: AdminEvictSubscriptions :execrows
-- Step 6 of 8 — subscriptions directly tenant-owned (billing per-tenant).
DELETE FROM subscriptions
WHERE tenant_id = ANY($1::text[]);

-- tenantpredicate:exempt
-- name: AdminEvictTenantMembers :execrows
-- Step 7 of 8 — tenant_members directly tenant-owned.
DELETE FROM tenant_members
WHERE tenant_id = ANY($1::text[]);

-- tenantpredicate:exempt
-- name: AdminLockTenantsForEviction :many
-- First step of an eviction: locks the tenants rows, in id order so two evictions cannot
-- deadlock. A row inserted under a tenant (a source archive's reservation) takes a key
-- share lock on it, so it waits for the eviction and then fails, and nothing the eviction
-- listed can be added to behind it.
SELECT id FROM tenants WHERE id = ANY($1::text[]) ORDER BY id FOR UPDATE;

-- tenantpredicate:exempt
-- name: AdminEvictTenants :execrows
-- Step 8 of 8 — final hard delete of the tenants row. Uses `id` (the
-- self-table identity column) per TenantSelfTable convention.
DELETE FROM tenants
WHERE id = ANY($1::text[]);

-- name: AdminEvictMeteringCursors :execrows
-- SC-5 (ADR-13, plan metering-compute-loop) — GC the compute-metering cursors on
-- tenant eviction, so a reused/reprovisioned tenant_id cannot bill a stale
-- [old_last_metered_at, now()] window (resurrection double-bill). metering_cursor
-- has no FK to tenants, so ordering vs the other evict steps does not matter.
DELETE FROM metering_cursor
WHERE tenant_id = ANY($1::text[]);

-- =========================================================================
-- SOFT-DELETE LIFECYCLE (PostgresTenantDeletionStore — MEET-052)
-- =========================================================================

-- name: InsertPendingDeletion :exec
-- Idempotent INSERT: ON CONFLICT DO NOTHING preserves the original
-- requested_at / requested_by when the same tenant is re-requested
-- (matches legacy behavior). Callers immediately GetPendingDeletion to
-- read back the canonical record.
INSERT INTO tenants_pending_deletion
  (tenant_id, requested_by, reason, grace_until, force, requested_by_user_id)
VALUES
  ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id) DO NOTHING;

-- name: CancelPendingDeletion :execrows
-- The restore: removes the pending row only while it can still be restored, a request with
-- a grace period that has not ended and that no worker has claimed. The condition is read
-- under the row lock, with the database's clock, as the claim reads it (#874): of a restore
-- and a claim, one changes the row and the other finds nothing. No row changed means there
-- was nothing to restore.
DELETE FROM tenants_pending_deletion
WHERE tenant_id = $1 AND state = 'pending' AND NOT force AND grace_until > now();

-- name: GetPendingDeletion :one
-- Returns the pending deletion record for a tenant, or pgx.ErrNoRows
-- when none exists (wrapper maps ErrNoRows → (nil, nil) per legacy
-- contract).
SELECT tenant_id, requested_at, requested_by, reason, grace_until, force, attempt_count, state, started_at,
       last_error, last_error_code, last_error_kind, last_error_at
FROM tenants_pending_deletion
WHERE tenant_id = $1;

-- =========================================================================
-- TENANT DELETION WORKER (#874)
-- =========================================================================

-- tenantpredicate:exempt
-- name: ClaimDueTenantDeletions :many
-- Cross-tenant pool: the tenant deletion worker on the leader. Takes the requests whose
-- grace period ended (or that were forced) and the deletions whose worker's lease ran out,
-- moves them to 'deleting', holds them for the lease under a new token and counts the
-- attempt. tenant_id and lease_token are returned, and every later statement names both.
UPDATE tenants_pending_deletion
SET state = 'deleting',
    started_at = COALESCE(started_at, now()),
    lease_until = now() + make_interval(secs => @lease_seconds::double precision),
    lease_token = gen_random_uuid(),
    attempt_count = attempt_count + 1
WHERE tenant_id IN (
    SELECT p.tenant_id FROM tenants_pending_deletion p
    WHERE p.next_attempt_at <= now()
      AND ((p.state = 'pending' AND (p.force OR p.grace_until <= now()))
        OR (p.state = 'deleting' AND (p.lease_until IS NULL OR p.lease_until < now())))
    ORDER BY p.next_attempt_at
    LIMIT @batch
    FOR UPDATE SKIP LOCKED
)
RETURNING tenant_id, requested_by, requested_by_user_id, reason, force, attempt_count, started_at, lease_token;

-- name: SetTenantDeletionStep :execrows
UPDATE tenants_pending_deletion SET step = @step
WHERE tenant_id = @tenant_id AND state = 'deleting' AND lease_token = @lease_token;

-- name: DeferTenantDeletion :execrows
-- Ends an attempt that has more to do: records why and when to look again, and releases the
-- lease. A worker whose lease was taken over changes nothing.
UPDATE tenants_pending_deletion
SET last_error = @last_error, last_error_code = @last_error_code, last_error_kind = @last_error_kind,
    last_error_at = now(), next_attempt_at = @next_attempt_at,
    lease_until = NULL, lease_token = NULL
WHERE tenant_id = @tenant_id AND state = 'deleting' AND lease_token = @lease_token;

-- name: LockClaimedTenantDeletion :one
-- First statement of the purge's transaction: the claimed row, locked, under this worker's
-- token. No row means another worker holds the deletion and this purge must not run.
SELECT tenant_id FROM tenants_pending_deletion
WHERE tenant_id = @tenant_id AND state = 'deleting' AND lease_token = @lease_token
FOR UPDATE;

-- name: CountTenantCustomDomains :one
-- The custom domains left under the tenant. The project deletion removes a project's domains
-- through the domain provisioner (#2001), so one left here is a defect the purge reports:
-- their foreign key to tenants would refuse the tenant's delete anyway.
SELECT count(*)::bigint FROM custom_domains WHERE tenant_id = @tenant_id;

-- name: MoveAccountSubscriptionOffTenant :execrows
-- A subscription belongs to the Account (one per Account); its tenant_id names the team it
-- was opened under. When that team is purged and the Account has another, the subscription
-- moves to the Account's oldest other team instead of going with the purged one, which would
-- drop the billing of every other team of the Account.
UPDATE subscriptions s
SET tenant_id = o.id, updated_at = now()
FROM (
    SELECT t.id, t.account_id FROM tenants t
    JOIN tenants purged ON purged.id = @tenant_id AND purged.account_id = t.account_id
    WHERE t.id <> @tenant_id
    ORDER BY t.created_at, t.id
    LIMIT 1
) o
WHERE s.tenant_id = @tenant_id AND s.account_id = o.account_id;

-- name: CountLiveStripeSubscriptionsOfTenant :one
-- After MoveAccountSubscriptionOffTenant: a subscription still under the team is the one of
-- an Account with no other team. One that Stripe still bills must end first, or the purge
-- would remove the platform's record of a subscription that keeps charging: ending counts
-- those the customer cancelled at the end of their period (#2002), which end on their own.
SELECT count(*)::bigint AS live,
       count(*) FILTER (WHERE cancel_at_period_end)::bigint AS ending
FROM subscriptions
WHERE tenant_id = @tenant_id AND stripe_subscription_id IS NOT NULL AND stripe_subscription_id <> ''
  AND status NOT IN ('canceled', 'incomplete_expired');

-- name: CountBillableUnreportedUsage :one
-- Usage of the team not yet reported to Stripe that its Account's subscription can still
-- bill: a live subscription with a Stripe item. The console's reporter finds a record's
-- subscription through its team, so the purge waits for these (#2002).
SELECT count(*)::bigint FROM usage_records ur
JOIN tenants t ON t.id = ur.tenant_id
JOIN subscriptions s ON s.account_id = t.account_id
WHERE ur.tenant_id = @tenant_id AND NOT ur.reported_to_stripe AND ur.quantity > 0
  AND s.stripe_subscription_item_id IS NOT NULL AND s.stripe_subscription_item_id <> ''
  AND s.status NOT IN ('canceled', 'incomplete_expired');

-- name: CountUnreportedUsage :one
-- The team's usage never reported to Stripe, which the purge removes once nothing can bill it.
SELECT count(*)::bigint FROM usage_records
WHERE tenant_id = @tenant_id AND NOT reported_to_stripe AND quantity > 0;

-- name: PurgeTenantUsageRecords :execrows
-- The tenant's usage records, whose foreign key to tenants restricts the tenant's delete.
DELETE FROM usage_records WHERE tenant_id = @tenant_id;

-- name: InsertTenantTombstone :one
-- The tombstone of a purge, in the purge's transaction. RETURNING says whether this
-- transaction wrote it: a tenant is purged once.
INSERT INTO tenant_tombstones
  (tenant_id, tenant_slug, requested_by, requested_by_user_id, reason, resources_cleaned, resources_failed)
VALUES
  (@tenant_id, @tenant_slug, @requested_by, @requested_by_user_id, @reason, @resources_cleaned, NULL)
RETURNING tenant_id, deleted_at;

-- name: GetTenantSlug :one
SELECT slug FROM tenants WHERE id = @tenant_id;

-- name: GetTenantTombstone :one
SELECT tenant_id, deleted_at, reason, requested_by_user_id FROM tenant_tombstones WHERE tenant_id = @tenant_id;

-- name: CountTenantProjects :one
SELECT count(*)::bigint FROM projects WHERE tenant_id = @tenant_id;

-- name: ListTenantProjectsForDeletion :many
SELECT id, name FROM projects WHERE tenant_id = @tenant_id ORDER BY name;

-- tenantpredicate:exempt
-- name: IsLastTeamOfLiveSubscription :one
-- Whether deleting the team would leave its Account's Stripe subscription billing with no team:
-- the subscription still bills and will go on (a Stripe subscription neither cancelled nor set
-- to end with its period) and every other team of
-- the Account is being deleted too. Runs on the worker's pool: the request's tenant scope sees
-- neither the Account's other teams nor a subscription opened under one of them (#2002).
SELECT EXISTS (
    SELECT 1 FROM tenants t
    JOIN subscriptions s ON s.account_id = t.account_id
    WHERE t.id = @tenant_id
      AND s.stripe_subscription_id IS NOT NULL AND s.stripe_subscription_id <> ''
      AND s.status NOT IN ('canceled', 'incomplete_expired')
      AND NOT s.cancel_at_period_end
      AND NOT EXISTS (
          SELECT 1 FROM tenants o
          WHERE o.account_id = t.account_id AND o.id <> t.id
            AND NOT EXISTS (SELECT 1 FROM tenants_pending_deletion p WHERE p.tenant_id = o.id)
      )
)::boolean;

-- tenantpredicate:exempt
-- name: GetTenantAccountID :one
SELECT account_id FROM tenants WHERE id = @tenant_id;

-- name: LockAccountForTenantDeletion :exec
-- Serializes the deletion requests of one Account's teams (#2002): each reads whether its team
-- is the Account's last and records its request under this transaction lock, so two teams of
-- one Account deleted at once cannot both find the other still there.
SELECT pg_advisory_xact_lock(hashtext('tenant-deletion-account:' || @account_id::text));
