-- queries/teams.sql — sqlc query definitions for the tenant_members
-- + users tables (team membership domain).
--
-- T2.1 (Batch A #5) of plan 2026-05-29-sqlc-migration-plan
-- v1.3. tenant_members IS multi-tenant (in TenantOwnedTables); users
-- queries use id/username principal lookup paths (tenantpredicate:
-- exempt — JWT middleware authenticates upstream).
--
-- AUDIT-7: ListMembers + GetMember reads users.username (provider-
-- agnostic) via JOIN, replacing the earlier "github-" prefix strip
-- on user id.

-- name: ListTenantMembers :many
-- Returns all members of a tenant with their roles, ordered by role
-- then username for consistent UI output.
SELECT u.username, COALESCE(u.email, '') AS email, tm.role, tm.created_at
FROM tenant_members tm
JOIN users u ON tm.user_id = u.id
WHERE tm.tenant_id = $1
ORDER BY tm.role, u.username;

-- name: CountTenantMembers :one
-- Plan enforcement: seats in use, gated against plan_limits.seats.
SELECT COUNT(*)::int FROM tenant_members
WHERE tenant_id = $1;

-- name: AddTenantMember :exec
-- Idempotent: ON CONFLICT (tenant_id, user_id) DO NOTHING preserves
-- the original role + created_at when the same user is re-added.
INSERT INTO tenant_members (tenant_id, user_id, role)
VALUES ($1, $2, $3)
ON CONFLICT (tenant_id, user_id) DO NOTHING;

-- name: RemoveTenantMember :exec
-- Idempotent: deleting a non-member returns nil (legacy contract).
DELETE FROM tenant_members
WHERE tenant_id = $1 AND user_id = $2;

-- name: UpdateTenantMemberRole :execrows
-- Wrapper maps rows-affected=0 → domain.ErrMemberNotFound so the
-- handler can surface 404 for non-members.
UPDATE tenant_members
SET role = $1
WHERE tenant_id = $2 AND user_id = $3;

-- name: GetTenantMember :one
-- Single-member lookup for authorization checks. AUDIT-7: surfaces
-- username via JOIN to users (provider-agnostic).
SELECT u.username, COALESCE(u.email, '') AS email, tm.role, tm.created_at
FROM tenant_members tm
JOIN users u ON tm.user_id = u.id
WHERE tm.tenant_id = $1 AND tm.user_id = $2;

-- tenantpredicate:exempt
-- name: GetUsernameByUserID :one
-- AUDIT-10: used by /whoami to surface a meaningful display when the
-- JWT has no email claim. Principal lookup (WHERE id = $1), so
-- cross-tenant by design — JWT middleware authenticates upstream.
SELECT username FROM users WHERE id = $1;

-- tenantpredicate:exempt
-- name: GetUserByUsername :one
-- AUDIT-7: provider-agnostic user lookup by username (no "github-"
-- prefix assumption). Principal lookup; JWT middleware authenticates
-- upstream.
SELECT id, COALESCE(email, '') AS email, COALESCE(display_name, '') AS display_name
FROM users WHERE username = $1;

-- tenantpredicate:exempt
-- name: GetUserByEmail :one
-- The console invites a colleague by e-mail address (loop-console#724).
-- users.email is unique (idx_users_email_unique); the comparison ignores
-- case, as an address typed into the Invite dialog may differ in case.
-- Principal lookup; JWT middleware authenticates upstream.
SELECT id, username, COALESCE(email, '') AS email, COALESCE(display_name, '') AS display_name
FROM users WHERE lower(email) = lower($1);

-- name: CountSeatsInUse :one
-- Plan enforcement: seats in use, gated against plan_limits.seats. A pending,
-- unexpired invite holds its seat until it is accepted, revoked or expires
-- (migration 000097).
SELECT (
    (SELECT COUNT(*) FROM tenant_members WHERE tenant_members.tenant_id = $1)
  + (SELECT COUNT(*) FROM team_invites
      WHERE team_invites.tenant_id = $1 AND accepted_at IS NULL AND expires_at > now())
)::int AS seats;

-- name: UpsertTeamInvite :one
-- Inviting an address again refreshes its pending invite: new role, inviter
-- and expiry.
INSERT INTO team_invites (tenant_id, email, role, invited_by, expires_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (tenant_id, email) WHERE accepted_at IS NULL
DO UPDATE SET role = EXCLUDED.role, invited_by = EXCLUDED.invited_by,
              created_at = now(), expires_at = EXCLUDED.expires_at
RETURNING id, email, role, created_at, expires_at;

-- name: ListPendingTeamInvites :many
-- Expired invites are listed too, so the team can see and revoke them.
SELECT id, email, role, created_at, expires_at
FROM team_invites
WHERE tenant_id = $1 AND accepted_at IS NULL
ORDER BY created_at, email;

-- name: DeleteTeamInvite :execrows
DELETE FROM team_invites
WHERE tenant_id = $1 AND id = $2 AND accepted_at IS NULL;

-- name: LockPendingTeamInvite :many
-- The address's pending, unexpired invite, which holds a seat, locked for the
-- rest of the transaction. loop-console locks the same row to accept it, so an
-- acceptance and a refresh or an addition never both act on it: the second one
-- reads the row again once the first commits, and no longer finds it if it
-- was accepted.
SELECT id FROM team_invites
WHERE tenant_id = $1 AND email = $2 AND accepted_at IS NULL AND expires_at > now()
FOR UPDATE;

-- name: IsTenantMemberByEmail :one
-- Whether the address belongs to a member of the tenant; addresses are compared
-- in their normalized form.
SELECT EXISTS (
    SELECT 1 FROM tenant_members m JOIN users u ON u.id = m.user_id
    WHERE m.tenant_id = sqlc.arg(tenant_id) AND lower(btrim(u.email)) = sqlc.arg(email)::text
) AS member;

-- name: IsTenantMember :one
SELECT EXISTS (
    SELECT 1 FROM tenant_members WHERE tenant_id = $1 AND user_id = $2
) AS member;

-- name: LockTeamSeats :exec
-- Serializes every operation that takes a seat of the team, for the rest of the
-- transaction. loop-console takes the same lock, on the same key, to accept an
-- invite (acceptInvites in its internal/auth/tenant.go), so an acceptance never
-- runs between a count here and the write after it.
SELECT pg_advisory_xact_lock(hashtext('team-seats:' || $1::text));

-- name: DeletePendingTeamInviteByEmail :exec
-- A person added directly no longer needs the invite that held their seat.
DELETE FROM team_invites
WHERE tenant_id = $1 AND email = $2 AND accepted_at IS NULL;
