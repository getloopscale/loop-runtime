-- Who accepted which version of the platform's legal terms, and when
-- (getloopscale/loop-console#504).
--
-- The Terms of Service, Privacy Policy and DPA are published outside the
-- platform. loop-console knows their current version from its configuration
-- (LEGAL_TERMS_VERSION) and asks every person to accept it before using the
-- console; a new version asks again. This table is the record: one row per
-- Kratos identity and version, with the email the person signed in with at
-- that moment, so the record survives a later change of address.
--
-- An acceptance belongs to a person, not to a tenant: the same person accepts
-- once for every team they belong to. So the table carries no tenant_id and no
-- row level security, like accounts and users. Only loop-console reads and
-- writes it; the engine never queries it.
--
-- Rows are never updated or deleted by the application: accepting the same
-- version again is an INSERT ... ON CONFLICT DO NOTHING, so the first
-- acceptance is the one kept.

BEGIN;

CREATE TABLE IF NOT EXISTS legal_terms_acceptances (
    identity_id   TEXT NOT NULL CHECK (char_length(identity_id) BETWEEN 1 AND 200),
    email         TEXT NOT NULL DEFAULT '',
    terms_version TEXT NOT NULL CHECK (char_length(terms_version) BETWEEN 1 AND 100),
    accepted_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (identity_id, terms_version)
);

-- loop-console reads and inserts. 000063 gives loop_console default privileges
-- on new tables; the explicit grant keeps the access readable here and holds
-- where the migrator is not the role that ran 000063.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'GRANT SELECT, INSERT ON legal_terms_acceptances TO loop_console';
    END IF;
END
$$;

COMMIT;
