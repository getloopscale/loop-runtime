-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Turns github_webhook_deliveries into the durable inbox of GitHub webhook deliveries (#879).
--
-- The handler answered 200 and processed each delivery in a goroutine of its own: no bound
-- on how many ran at once, a delivery GitHub sent twice deployed twice, and a pod that
-- restarted lost what it had accepted. The table had the delivery id as its key and no
-- writer. Now the handler inserts every delivery it accepts, payload included, before it
-- answers; a delivery id already there is a duplicate and is not processed again. A fixed
-- pool of workers per API pod claims due deliveries with FOR UPDATE SKIP LOCKED and holds
-- each for a lease, so a pod that dies mid-delivery leaves it to another worker once the
-- lease ends.
--
-- state:
--   pending    accepted and not done yet; due at next_attempt_at, held while lease_until
--              is in the future.
--   completed  processed. The payload is cleared; the row stays for the dedup window and
--              the build GC removes it after that (DeleteOldWebhookDeliveries).
--   dead       failed max attempts, or could never be processed. Kept with its payload
--              until someone looks at it; loop_runtime_github_webhook_inbox_dead alerts.
--   superseded not processed, because a later delivery about the same subject was
--              received. The payload is cleared and the row ages out as a completed one.
--
-- subject names what a delivery is about: a branch of a repository for a push, a pull
-- request whose event opens, updates or closes its preview, an installation created or
-- deleted. Events the platform does nothing with (a label, a suspension) have none, so
-- they never supersede one it acts on. Each of those events carries the whole state the platform
-- acts on, so only the latest one of a subject is worth processing: a retried push must not
-- deploy over a newer one, nor a retried "created" bring back a deleted installation. A
-- worker claims a delivery only when it is the latest of its subject and no other delivery
-- of the subject is held; older pending ones are superseded. NULL: no ordering applies.
-- seq is the order deliveries were recorded in, which received_at cannot give when two
-- share a timestamp, and the delivery id (a GUID) does not give at all.
--
-- lease_token fences a claim: completing, retrying or burying a delivery names the token
-- of the claim, so a worker whose lease ran out and was taken over changes nothing.
--
-- Rows from before this migration were never processed through the table (it had no
-- writer), so they are marked completed and age out with the GC.

BEGIN;

ALTER TABLE github_webhook_deliveries
    ADD COLUMN IF NOT EXISTS payload BYTEA,
    ADD COLUMN IF NOT EXISTS state TEXT NOT NULL DEFAULT 'pending',
    ADD COLUMN IF NOT EXISTS attempts INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN IF NOT EXISTS lease_until TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS lease_token UUID,
    ADD COLUMN IF NOT EXISTS last_error TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS completed_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS subject TEXT,
    ADD COLUMN IF NOT EXISTS seq BIGINT GENERATED ALWAYS AS IDENTITY;

UPDATE github_webhook_deliveries
SET state = 'completed', completed_at = received_at
WHERE payload IS NULL AND completed_at IS NULL;

ALTER TABLE github_webhook_deliveries
    ADD CONSTRAINT github_webhook_deliveries_state_check
        CHECK (state IN ('pending', 'completed', 'dead', 'superseded')),
    -- maxBodySize of the webhook handler (internal/github/webhook).
    ADD CONSTRAINT github_webhook_deliveries_payload_size_check
        CHECK (payload IS NULL OR octet_length(payload) <= 10485760),
    ADD CONSTRAINT github_webhook_deliveries_pending_payload_check
        CHECK (state <> 'pending' OR payload IS NOT NULL),
    ADD CONSTRAINT github_webhook_deliveries_completed_at_check
        CHECK ((state IN ('completed', 'superseded')) = (completed_at IS NOT NULL)),
    ADD CONSTRAINT github_webhook_deliveries_last_error_size_check
        CHECK (octet_length(last_error) <= 4096);

CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_due
    ON github_webhook_deliveries (next_attempt_at) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_completed
    ON github_webhook_deliveries (completed_at) WHERE state IN ('completed', 'superseded');
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_subject
    ON github_webhook_deliveries (subject, seq) WHERE subject IS NOT NULL;

COMMIT;
