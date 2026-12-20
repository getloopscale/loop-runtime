-- Drops the early access list. Who was let in, and in which wave, is lost.
--
-- CAUTION when running: unset EARLY_ACCESS_GATE on loop-console first, or
-- every new user is refused because the table it reads is gone.

BEGIN;

DROP TABLE IF EXISTS early_access_grants;

COMMIT;
