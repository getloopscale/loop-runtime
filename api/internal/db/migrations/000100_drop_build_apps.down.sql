-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Brings back the empty build_apps table as 000099 left it: the columns, the keys, the
-- index, the cascade from builds and the worker role's grant. No row comes back, as the
-- table never held one the API wrote. The request and console roles get theirs from the
-- default privileges of 000062 and 000063.

BEGIN;

CREATE TABLE build_apps (
    id uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
    build_id text NOT NULL REFERENCES builds(id) ON DELETE CASCADE,
    app_name text NOT NULL,
    status text DEFAULT 'PENDING'::text NOT NULL,
    duration_ms integer,
    error text,
    image_digest text,
    url text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT build_apps_build_id_app_name_key UNIQUE (build_id, app_name)
);

CREATE INDEX idx_build_apps_build_id ON build_apps (build_id);

COMMENT ON INDEX idx_build_apps_build_id IS
  'deep-review-2026-05-10 T3.2 — required for FK cascade delete + GetBuildApps query.';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_worker') THEN
        EXECUTE 'GRANT SELECT, INSERT, UPDATE, DELETE ON build_apps TO loop_runtime_worker';
    END IF;
END
$$;

COMMIT;
