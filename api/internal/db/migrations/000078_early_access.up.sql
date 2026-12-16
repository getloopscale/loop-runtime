-- Early access in waves (getloopscale/loop-console, owner decision of 2026-12-13).
--
-- early_access_grants holds the hex SHA-256 of each address allowed to create
-- an account, trimmed and lowercased like waitlist_email_hashes. While
-- loop-console runs with EARLY_ACCESS_GATE on, a user with no team yet gets an
-- account only when the hash of their email is here; a user who already has a
-- team, or was added to someone else's, is never asked.
--
-- An operator adds a wave with `cloud-api grant-early-access <wave>`, reading
-- one hash per line. The addresses stay with the website, which sends the
-- email that tells each person their access is open. The table is separate
-- from the waiting list so the team and people who never joined the list can
-- be let in too.

BEGIN;

CREATE TABLE IF NOT EXISTS early_access_grants (
    email_sha256 TEXT PRIMARY KEY CHECK (email_sha256 ~ '^[0-9a-f]{64}$'),
    wave         TEXT NOT NULL CHECK (wave ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    granted_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'GRANT SELECT, INSERT ON early_access_grants TO loop_console';
    END IF;
END
$$;

COMMIT;
