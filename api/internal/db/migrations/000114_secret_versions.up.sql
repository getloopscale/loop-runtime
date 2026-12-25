-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Immutable versions of a scope's secrets.
--
-- A scope is (tenant, project, environment, app); the app is empty for the secrets of the
-- whole environment. The secrets table keeps what the scope holds now, and the cells of the
-- delivery path older than this migration read it through the broker as before. Every change
-- of a scope (a secret set, or a secret deleted that existed) also records a new version of
-- the scope: its number, one more than the one before, and a copy of the ciphertext of every
-- secret the scope holds after the change. A version never changes. A delivery revision names
-- the version its pods consume, so a later change reaches the pods only through a later
-- revision, and a revision restored after a failure gets the values it was certified with.
--
-- Revoking the earlier values of one secret marks every version whose entry for it differs
-- from what the scope holds now (or every version holding it, once it is deleted). The broker
-- does not serve an entry of a revoked version again, and a revision that needs one cannot be
-- restored.
--
-- The functions raise these errors:
--   LS001 a NULL or empty argument

BEGIN;

-- The newest version of each scope. Its row is the scope's lock: every change of the scope
-- takes it first, so two changes of one scope get consecutive numbers in the order they
-- commit, each over what the other left.
CREATE TABLE secret_version_heads (
    tenant_id   TEXT   NOT NULL,
    project_id  TEXT   NOT NULL,
    environment TEXT   NOT NULL,
    app         TEXT   NOT NULL,
    version     BIGINT NOT NULL CHECK (version >= 0),
    version_id  UUID,
    PRIMARY KEY (tenant_id, project_id, environment, app),
    CHECK ((version = 0) = (version_id IS NULL))
);

CREATE TABLE secret_versions (
    version_id  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   TEXT        NOT NULL,
    project_id  TEXT        NOT NULL,
    environment TEXT        NOT NULL,
    app         TEXT        NOT NULL,
    version     BIGINT      NOT NULL CHECK (version > 0),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ,
    UNIQUE (tenant_id, project_id, environment, app, version)
);

CREATE TABLE secret_version_entries (
    version_id      UUID  NOT NULL REFERENCES secret_versions (version_id) ON DELETE CASCADE,
    tenant_id       TEXT  NOT NULL,
    name            TEXT  NOT NULL,
    encrypted_value BYTEA NOT NULL,
    PRIMARY KEY (version_id, name)
);

-- A version's content never changes; its revocation is the one write it takes, once.
CREATE FUNCTION secret_version_immutable_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- A field of OLD is read only under its table's name: PL/pgSQL resolves it when it plans
    -- the expression, whatever the other operands are.
    IF TG_TABLE_NAME = 'secret_versions' THEN
        IF OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL
           AND (to_jsonb(NEW) - 'revoked_at') = (to_jsonb(OLD) - 'revoked_at') THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION '% rows never change but by a revocation', TG_TABLE_NAME USING ERRCODE = 'check_violation';
END
$$;

CREATE TRIGGER secret_versions_immutable BEFORE UPDATE ON secret_versions
    FOR EACH ROW EXECUTE FUNCTION secret_version_immutable_guard();
CREATE TRIGGER secret_version_entries_immutable BEFORE UPDATE ON secret_version_entries
    FOR EACH ROW EXECUTE FUNCTION secret_version_immutable_guard();

-- Sets the secret p_name of a scope to p_encrypted_value, or deletes it when the value is
-- NULL, and records the scope's new version when the scope changed, all in one statement.
-- Returns whether the scope changed, whether the secret was created, and the version the
-- scope holds after the call (none for a scope that never held a secret).
CREATE FUNCTION secret_write(p_id TEXT, p_tenant_id TEXT, p_project_id TEXT, p_environment TEXT,
    p_app TEXT, p_name TEXT, p_encrypted_value BYTEA)
RETURNS TABLE (changed BOOLEAN, created BOOLEAN, version_id UUID, version BIGINT)
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    head public.secret_version_heads;
    was_created BOOLEAN := false;
    removed BIGINT := 0;
    next_id UUID;
BEGIN
    IF num_nulls(p_id, p_tenant_id, p_project_id, p_environment, p_app, p_name) > 0
       OR p_id = '' OR p_tenant_id = '' OR p_name = '' THEN
        RAISE EXCEPTION 'secret_write takes no NULL or empty identity' USING ERRCODE = 'LS001';
    END IF;
    INSERT INTO public.secret_version_heads (tenant_id, project_id, environment, app, version)
    VALUES (p_tenant_id, p_project_id, p_environment, p_app, 0)
    ON CONFLICT DO NOTHING;
    SELECT * INTO STRICT head FROM public.secret_version_heads h
    WHERE h.tenant_id = p_tenant_id AND h.project_id = p_project_id
      AND h.environment = p_environment AND h.app = p_app
    FOR UPDATE;

    IF p_encrypted_value IS NULL THEN
        DELETE FROM public.secrets s
        WHERE s.tenant_id = p_tenant_id AND s.project_id = p_project_id
          AND s.environment = p_environment AND s.app = p_app AND s.name = p_name;
        GET DIAGNOSTICS removed = ROW_COUNT;
        IF removed = 0 THEN
            RETURN QUERY SELECT false, false, head.version_id, head.version;
            RETURN;
        END IF;
    ELSE
        INSERT INTO public.secrets AS s (id, tenant_id, project_id, environment, app, name, encrypted_value)
        VALUES (p_id, p_tenant_id, p_project_id, p_environment, p_app, p_name, p_encrypted_value)
        ON CONFLICT (tenant_id, project_id, environment, app, name)
        DO UPDATE SET encrypted_value = EXCLUDED.encrypted_value, updated_at = now()
        RETURNING (xmax = 0) INTO was_created;
    END IF;

    INSERT INTO public.secret_versions (tenant_id, project_id, environment, app, version)
    VALUES (p_tenant_id, p_project_id, p_environment, p_app, head.version + 1)
    RETURNING secret_versions.version_id INTO next_id;
    INSERT INTO public.secret_version_entries (version_id, tenant_id, name, encrypted_value)
    SELECT next_id, s.tenant_id, s.name, s.encrypted_value FROM public.secrets s
    WHERE s.tenant_id = p_tenant_id AND s.project_id = p_project_id
      AND s.environment = p_environment AND s.app = p_app;
    UPDATE public.secret_version_heads h SET version = head.version + 1, version_id = next_id
    WHERE h.tenant_id = p_tenant_id AND h.project_id = p_project_id
      AND h.environment = p_environment AND h.app = p_app;
    RETURN QUERY SELECT true, was_created, next_id, head.version + 1;
END
$$;

-- Revokes every version of a scope that holds a value of p_name other than the one the scope
-- holds now: all the versions holding p_name once the secret is deleted. Returns how many
-- versions it revoked; a repeated call revokes none.
CREATE FUNCTION secret_revoke_previous_values(p_tenant_id TEXT, p_project_id TEXT, p_environment TEXT,
    p_app TEXT, p_name TEXT)
RETURNS BIGINT
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    revoked BIGINT;
BEGIN
    IF num_nulls(p_tenant_id, p_project_id, p_environment, p_app, p_name) > 0
       OR p_tenant_id = '' OR p_name = '' THEN
        RAISE EXCEPTION 'secret_revoke_previous_values takes no NULL or empty identity' USING ERRCODE = 'LS001';
    END IF;
    -- The scope's lock: no change of the scope runs between reading what it holds and revoking.
    PERFORM 1 FROM public.secret_version_heads h
    WHERE h.tenant_id = p_tenant_id AND h.project_id = p_project_id
      AND h.environment = p_environment AND h.app = p_app
    FOR UPDATE;
    UPDATE public.secret_versions v SET revoked_at = now()
    FROM public.secret_version_entries e
    WHERE e.version_id = v.version_id AND e.name = p_name
      AND v.tenant_id = p_tenant_id AND v.project_id = p_project_id
      AND v.environment = p_environment AND v.app = p_app AND v.revoked_at IS NULL
      AND e.encrypted_value IS DISTINCT FROM (
          SELECT s.encrypted_value FROM public.secrets s
          WHERE s.tenant_id = p_tenant_id AND s.project_id = p_project_id
            AND s.environment = p_environment AND s.app = p_app AND s.name = p_name);
    GET DIAGNOSTICS revoked = ROW_COUNT;
    RETURN revoked;
END
$$;

ALTER TABLE secret_version_heads ENABLE ROW LEVEL SECURITY;
ALTER TABLE secret_version_heads FORCE ROW LEVEL SECURITY;
ALTER TABLE secret_versions ENABLE ROW LEVEL SECURITY;
ALTER TABLE secret_versions FORCE ROW LEVEL SECURITY;
ALTER TABLE secret_version_entries ENABLE ROW LEVEL SECURITY;
ALTER TABLE secret_version_entries FORCE ROW LEVEL SECURITY;

CREATE POLICY secret_version_heads_tenant_isolation ON secret_version_heads
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY secret_versions_tenant_isolation ON secret_versions
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY secret_version_entries_tenant_isolation ON secret_version_entries
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

-- Privileges. 000062 and 000063 grant the request role and loop_console every new table by
-- default, and PUBLIC may execute every new function. The request role writes a scope only
-- through secret_write and revokes only through secret_revoke_previous_values; it reads its
-- tenant's rows. The worker renders delivery revisions across tenants: it reads which version
-- a scope holds and the names of its secrets, never their ciphertext. loop_console gets none.
REVOKE ALL ON secret_version_heads, secret_versions, secret_version_entries FROM PUBLIC;
REVOKE ALL ON FUNCTION secret_version_immutable_guard() FROM PUBLIC;
REVOKE ALL ON FUNCTION secret_write(TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, BYTEA) FROM PUBLIC;
REVOKE ALL ON FUNCTION secret_revoke_previous_values(TEXT, TEXT, TEXT, TEXT, TEXT) FROM PUBLIC;
REVOKE ALL ON secret_version_heads, secret_versions, secret_version_entries FROM loop_runtime_worker;
GRANT SELECT ON secret_version_heads, secret_versions TO loop_runtime_worker;
GRANT SELECT (version_id, tenant_id, name) ON secret_version_entries TO loop_runtime_worker;
CREATE POLICY secret_version_heads_worker_cross_tenant ON secret_version_heads FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY secret_versions_worker_cross_tenant ON secret_versions FOR SELECT TO loop_runtime_worker USING (true);
CREATE POLICY secret_version_entries_worker_cross_tenant ON secret_version_entries FOR SELECT TO loop_runtime_worker USING (true);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON secret_version_heads, secret_versions, secret_version_entries FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON secret_version_heads, secret_versions, secret_version_entries FROM loop_runtime_api';
        -- secret_write and secret_revoke_previous_values run as the caller: the request role
        -- needs the rows they write, under its tenant's policies. The triggers keep a version
        -- as it was recorded; nothing grants DELETE.
        EXECUTE 'GRANT SELECT, INSERT, UPDATE ON secret_version_heads TO loop_runtime_api';
        EXECUTE 'GRANT SELECT, INSERT, UPDATE ON secret_versions TO loop_runtime_api';
        EXECUTE 'GRANT SELECT, INSERT ON secret_version_entries TO loop_runtime_api';
        EXECUTE 'GRANT EXECUTE ON FUNCTION secret_write(TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, BYTEA) TO loop_runtime_api';
        EXECUTE 'GRANT EXECUTE ON FUNCTION secret_revoke_previous_values(TEXT, TEXT, TEXT, TEXT, TEXT) TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
