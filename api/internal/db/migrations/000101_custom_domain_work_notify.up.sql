-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Wakes the domain provisioner when a domain has work for it (#1352).
--
-- The provisioner scans every 30 seconds, and the API that marks a domain verified or
-- removing may run in another process than the provisioner (another API replica, or the
-- controller binary). Without a signal a removal waited up to 30 seconds for the scan
-- before anything was pushed. Every commit that moves a domain into verified or removing
-- now sends a notification on loop_runtime_domain_work, with the domain as its payload;
-- the provisioner LISTENs on it (domainsadapter.WorkListener) and scans at once. The
-- notification is sent on commit, so the provisioner never reads a row before it exists.
--
-- A trigger, not the store, so that every writer is covered: the DELETE handler, the
-- verification handler, the health checker and any later one. An update that leaves the
-- status as it was sends nothing: the provisioner claims its removing rows by writing
-- removing over removing on every scan, and a notification there would wake it forever.
-- Losing a notification costs only time: the 30 second scan still runs.

BEGIN;

CREATE OR REPLACE FUNCTION custom_domains_notify_work() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.status IN ('verified', 'removing')
       AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM NEW.status) THEN
        PERFORM pg_notify('loop_runtime_domain_work', NEW.domain);
    END IF;
    RETURN NULL;
END
$$;

DROP TRIGGER IF EXISTS custom_domains_notify_work ON custom_domains;
CREATE TRIGGER custom_domains_notify_work
    AFTER INSERT OR UPDATE OF status ON custom_domains
    FOR EACH ROW EXECUTE FUNCTION custom_domains_notify_work();

COMMIT;
