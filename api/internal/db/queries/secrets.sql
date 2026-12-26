-- queries/secrets.sql — sqlc query definitions for the secrets
-- table. T2.2 (Batch B #4) of plan
-- 2026-05-29-sqlc-migration-plan v1.3.
--
-- SEC-001: encrypted_value column stores AES-256-GCM ciphertext
-- (nonce || ciphertext) or plaintext (local dev only with nil key).
-- The wrapper enforces encryption — sqlc just persists the bytes.
-- ListSecretNames NEVER returns the value column (defense-in-depth
-- against accidental leakage in admin/audit paths).
--
-- Multi-tenant — secrets is in TenantOwnedTables; every query
-- carries (tenant_id, project_id, environment, app, name) composite
-- scope.

-- name: WriteSecret :one
-- Sets one secret, or deletes it when encrypted_value is NULL, and records
-- the scope's new immutable version in the same statement (migration 000115,
-- secret_write). SEC-001: encrypted_value is Transit ciphertext; the wrapper
-- refuses to write anything else. created distinguishes INSERT from UPDATE;
-- changed is false only for a delete of a secret that did not exist.
SELECT w.changed::bool AS changed, w.created::bool AS created,
       w.version_id::uuid AS version_id, w.version::bigint AS version
FROM secret_write(sqlc.arg(id)::text, sqlc.arg(tenant_id)::text, sqlc.arg(project_id)::text,
    sqlc.arg(environment)::text, sqlc.arg(app)::text, sqlc.arg(name)::text,
    sqlc.narg(encrypted_value)::bytea) w;

-- name: RevokePreviousSecretValues :one
-- Revokes every version of the scope holding a value of the secret other
-- than the current one (secret_revoke_previous_values, migration 000115).
SELECT secret_revoke_previous_values(sqlc.arg(tenant_id)::text, sqlc.arg(project_id)::text,
    sqlc.arg(environment)::text, sqlc.arg(app)::text, sqlc.arg(name)::text)::bigint AS revoked;

-- name: GetSecretVersionHead :one
-- The version a scope holds now. A scope that never held a secret has no
-- row; one whose every secret was deleted holds an empty version.
SELECT h.version_id::uuid AS version_id, h.version
FROM secret_version_heads h
WHERE h.tenant_id = $1 AND h.project_id = $2 AND h.environment = $3 AND h.app = $4
  AND h.version_id IS NOT NULL;

-- name: GetSecretVersionEntry :one
-- One secret of one version, for the broker. The tenant predicate binds the
-- version to the tenant the broker authorized; revoked_at tells a revoked
-- version from one that never held the name.
SELECT e.encrypted_value, v.revoked_at
FROM secret_version_entries e
JOIN secret_versions v ON v.version_id = e.version_id
WHERE v.tenant_id = $1 AND e.tenant_id = $1 AND v.version_id = $2 AND e.name = $3;

-- name: ListSecretNames :many
-- Returns metadata (name, environment, app) — NEVER the value
-- column. Alphabetical by name (predictable CLI output).
SELECT name, environment, app
FROM secrets
WHERE tenant_id = $1 AND project_id = $2 AND environment = $3
ORDER BY name;

-- name: ListSecretsForResync :many
-- V9 L20: Returns name+app+encrypted_value for all secrets in an env tuple.
-- Used by the deploy-side resync hook: after envEnsurer ensures the
-- workload namespace exists, the builds handler iterates these rows and
-- (re)creates ExternalSecrets on the workload cluster so pods can mount
-- secrets that were `loopscale secret set` BEFORE the namespace existed.
--
-- Returns the encrypted column — the wrapper decrypts via SEC-001 AES-GCM
-- before passing values to the K8s sync. Caller MUST be on the resync
-- path (builds.go after EnsureEnvironment); other callers should use
-- ListSecretNames to avoid leaking values into unintended scopes.
SELECT name, app, encrypted_value
FROM secrets
WHERE tenant_id = $1 AND project_id = $2 AND environment = $3
ORDER BY app, name;

-- name: GetSecretEncryptedValue :one
-- One secret's stored value for the broker that External Secrets Operator
-- calls. Scoped by (tenant, project, environment, name); app is not part of
-- the broker's URL contract, so same-name secrets across apps of one
-- environment collapse to one row by design (ADR D2 of
-- 2026-06-10-j22-layer2-code-review-fixes). The wrapper decrypts it through
-- the same dispatcher every other read uses.
SELECT encrypted_value
FROM secrets
WHERE tenant_id = $1 AND project_id = $2 AND environment = $3 AND name = $4
ORDER BY app
LIMIT 1;
