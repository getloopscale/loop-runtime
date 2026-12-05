-- Drops the launch credit tables. The record of every grant is lost: which
-- accounts got the credit, when it expires and what was removed. The credits
-- already in Stripe stay on the customers' balances and are no longer expired
-- by anyone.
--
-- CAUTION when running: unset LAUNCH_CREDIT_STARTS_AT on loop-console first,
-- or its daily job and every signup log a failed enrolment.

BEGIN;

DROP TABLE IF EXISTS launch_credit_grants;
DROP TABLE IF EXISTS waitlist_email_hashes;

COMMIT;
