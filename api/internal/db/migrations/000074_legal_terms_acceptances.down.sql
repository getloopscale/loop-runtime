-- Drops the record of legal terms acceptances. Every acceptance is lost, and
-- with it the evidence of who accepted which version.
--
-- CAUTION when running: a loop-console with LEGAL_TERMS_VERSION set fails every
-- terms check without the table, and the dashboard blocks behind a retry
-- message. Unset LEGAL_TERMS_VERSION first.

BEGIN;

DROP TABLE IF EXISTS legal_terms_acceptances;

COMMIT;
