// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantpredicate

import "strings"

// TenantOwnedTables is the canonical list of tables that REQUIRE a
// `tenant_id = $N` predicate (or equivalent JOIN-based filter) in every
// SELECT / UPDATE / DELETE, AND a `tenant_id` column in every INSERT.
//
// This list is SECURITY-CRITICAL. Reviewed + signed off by
// platform-security-engineer + tenant-guardian per M-1 of
// MEET-2026-05-29-001 (sqlc T3 governance). Changes require their
// re-sign-off + a new T2 meeting.
//
// Initial list derived from the 19 forward-only migrations under
// api/internal/db/migrations/ (commits up through 000020). Tables that
// exist but are NOT tenant-owned (e.g., `cells` operational metadata,
// `schema_migrations` framework) are deliberately excluded.
//
// The `tenants` table itself is a SPECIAL CASE: it owns the tenant
// identity, so `tenant_id = $N` would be redundant. Queries on `tenants`
// should use `id = $N` filter. The gate exempts queries on the `tenants`
// table from the tenant_id predicate check (handled via TenantSelfTable).
//
// References:
//   - 2026-05-29-sqlc-migration-plan v1.2 § T0.5
//   - docs/decisions.md ADR-1 § Conflict 3
//     resolution + § 6 platform-security-engineer condition 1
//   - api/internal/db/schema.gen.sql (CI-rendered source of truth for
//     what tables actually exist)
var TenantOwnedTables = []string{
	"tenants", // self-table, exempted from tenant_id predicate (uses id = $N)
	"projects",
	"environments",
	"environment_targets",
	"builds",
	"releases",
	"release_app_attestations",
	"secrets",
	"audit_log",
	"scaling_configs",
	"app_scaling_config",
	"custom_domains",
	"idempotency_keys",
	"memberships",
	"tenant_members",
	"project_repositories", // T2.1 #3 add (project ↔ GitHub repo link; UNIQUE on repo_full_name, partitioned by tenant_id)
	"repositories",
	"preview_environments",
	"teams",
	"active_teams",
	"tenants_pending_deletion", // T1.4 add (PostgresTenantDeletionStore); replaces obsolete `tenant_deletion` stub
	"tenant_tombstones",        // T1.4 add (terminal-state audit record; keyed by tenant_id)
	"cost_counters",
	"subscriptions", // T2.2 #3 add (PostgresBootstrapStore + billing flows; PRIMARY KEY tenant_id, single-row-per-tenant)
	"users",         // tenant-scoped via owner_id / active_tenant_id
	"rollbacks",
	"artifacts",
	"artifact_invites",
	"scale_sync_queue",              // 000079: scales waiting for a running ArgoCD operation (#686)
	"project_deletions",             // 000088: project deletions the worker carries out (#1011)
	"registry_repository_deletions", // 000088: tenant image repositories to delete (#1018)
	"environment_demands",           // 000089: CPU and memory admitted per environment (#1027)
	"delivery_environments",         // 000092: environment UUIDs and delivery counters (#1094)
	"delivery_revisions",            // 000092: delivery revisions and their snapshots (#1094)
	"delivery_commands",             // 000092: the delivery outbox (#1094)
	"delivery_cell_states",          // 000093: acknowledged keys and accepted statuses per cell (#1094)
	"delivery_retired_uids",         // 000093: resource UIDs a rebinding replaced (#1094)
	"secret_version_heads",          // 000115: the version each secret scope holds
	"secret_versions",               // 000115: immutable versions of a secret scope
	"secret_version_entries",        // 000115: the ciphertext of each version
	"team_invites",                  // 000097: invites for addresses with no user yet (loop-console#880)
}

// TenantSelfTable is the table that IS the tenant identity. Queries on
// this table cannot use `tenant_id = $N` (no such column); they use
// `id = $N` instead. Exempt from the tenant_id predicate check.
const TenantSelfTable = "tenants"

// IsTenantOwned returns true if the given table name (case-insensitive)
// is in the tenant-owned list.
func IsTenantOwned(table string) bool {
	for _, t := range TenantOwnedTables {
		if strings.EqualFold(t, table) {
			return true
		}
	}
	return false
}

// IsTenantSelfTable returns true if the table is the `tenants` table
// itself.
func IsTenantSelfTable(table string) bool {
	return strings.EqualFold(table, TenantSelfTable)
}
