-- Invites to a team for an address that has no LoopScale user yet
-- (getloopscale/loop-console#880).
--
-- POST /api/v1/teams/members used to need an existing `users` row, and with
-- loop-console's early access gate on, a person not on a wave never gets one:
-- the gate runs before the row is written. An invite closes that loop. The
-- engine writes it when the address it is asked to add has no user; when that
-- person signs in with the same address, verified, loop-console accepts the
-- pending invite before the gate runs: it writes the user and the membership
-- and marks the invite accepted, in one transaction.
--
-- email is stored trimmed and lowercased, the form both services compare. One
-- invite per (tenant, address) is pending at a time; inviting again refreshes
-- it. A pending, unexpired invite holds a seat: the seat count is members plus
-- pending invites, so an owner cannot give out more invites than seats, and an
-- invitee who signs up is never refused at the door. Revoking an invite deletes
-- it and frees its seat.
--
-- Row level security like the other tenant tables (000062): the request role
-- reads and writes one tenant's invites, and loop_console every tenant's
-- (000063): it looks an address up across tenants when someone signs in. The
-- cross-tenant worker holds nothing here: no background path reads an invite,
-- and evicting a tenant removes its invites by the foreign key's cascade.

BEGIN;

CREATE TABLE IF NOT EXISTS team_invites (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    email       TEXT NOT NULL CHECK (email = lower(btrim(email)) AND email ~ '^[^@[:space:]]+@[^@[:space:]]+$' AND length(email) <= 320),
    role        TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    invited_by  TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    accepted_at TIMESTAMPTZ,
    accepted_by TEXT,
    CHECK (expires_at > created_at),
    CHECK ((accepted_at IS NULL) = (accepted_by IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_team_invites_pending
    ON team_invites (tenant_id, email)
    WHERE accepted_at IS NULL;

-- loop-console's lookup when someone signs in.
CREATE INDEX IF NOT EXISTS idx_team_invites_pending_email
    ON team_invites (email)
    WHERE accepted_at IS NULL;

ALTER TABLE team_invites ENABLE ROW LEVEL SECURITY;
ALTER TABLE team_invites FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS team_invites_tenant_isolation ON team_invites;
CREATE POLICY team_invites_tenant_isolation ON team_invites
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

REVOKE ALL ON team_invites FROM PUBLIC;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON team_invites FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON team_invites TO loop_runtime_api';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'REVOKE ALL ON team_invites FROM loop_runtime_worker';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON team_invites FROM loop_console';
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON team_invites TO loop_console';
        EXECUTE 'DROP POLICY IF EXISTS team_invites_cloud_cross_tenant ON team_invites';
        EXECUTE 'CREATE POLICY team_invites_cloud_cross_tenant ON team_invites '
             || 'TO loop_console USING (true) WITH CHECK (true)';
    END IF;
END
$$;

COMMIT;
