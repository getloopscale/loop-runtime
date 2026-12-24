-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors
--
-- The durable inbox of GitHub webhook deliveries (migration 000103, #879). Admin scoped:
-- a delivery names an installation, not a tenant, until it is processed.

-- tenantpredicate:exempt
-- name: AcceptWebhookDelivery :execrows
-- Records a delivery the handler accepted. 0 rows: the delivery id is already there, so
-- this is a copy GitHub sent again and nothing is processed.
INSERT INTO github_webhook_deliveries (delivery_id, event_type, payload, subject, state, next_attempt_at)
VALUES (@delivery_id, @event_type, @payload, sqlc.narg('subject'), 'pending', now())
ON CONFLICT (delivery_id) DO NOTHING;

-- tenantpredicate:exempt
-- name: SupersedeWebhookDeliveries :execrows
-- Marks superseded every pending delivery no worker holds whose subject has a delivery
-- received after it: only the latest of a subject is processed.
UPDATE github_webhook_deliveries d
SET state = 'superseded', completed_at = now(), payload = NULL, lease_until = NULL, lease_token = NULL
WHERE d.state = 'pending' AND d.subject IS NOT NULL
  AND (d.lease_until IS NULL OR d.lease_until < now())
  AND EXISTS (
    SELECT 1 FROM github_webhook_deliveries n
    WHERE n.subject = d.subject AND n.seq > d.seq
  );

-- tenantpredicate:exempt
-- name: ClaimWebhookDelivery :many
-- Takes the oldest due delivery no worker holds, holds it for the lease under a new token
-- and counts the attempt. A delivery with a subject is taken only when it is the latest of
-- its subject and no other delivery of the subject is held, so the deliveries of one
-- subject never run at once and never out of order.
UPDATE github_webhook_deliveries
SET lease_until = now() + make_interval(secs => @lease_seconds::double precision),
    lease_token = @lease_token,
    attempts = attempts + 1
WHERE delivery_id IN (
    SELECT d.delivery_id FROM github_webhook_deliveries d
    WHERE d.state = 'pending' AND d.next_attempt_at <= now()
      AND (d.lease_until IS NULL OR d.lease_until < now())
      AND (d.subject IS NULL OR NOT EXISTS (
        SELECT 1 FROM github_webhook_deliveries o
        WHERE o.subject = d.subject AND o.delivery_id <> d.delivery_id
          AND (o.seq > d.seq OR (o.state = 'pending' AND o.lease_until >= now()))
      ))
    ORDER BY d.next_attempt_at
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
RETURNING delivery_id, event_type, payload, attempts;

-- tenantpredicate:exempt
-- name: ConfirmWebhookDeliveryClaim :one
-- Whether a claim still stands, asked before the delivery runs: the claim's lease is
-- live under its token, and no other delivery of its subject was recorded after it or is
-- held. The claim's NOT EXISTS reads the snapshot its statement started with, so a later
-- delivery, or a claim another worker committed meanwhile, is not seen there; asked after
-- the claim commits, at least one of two crossed workers sees the other. False when the
-- token no longer names the claim.
SELECT EXISTS (
    SELECT 1 FROM github_webhook_deliveries d
    WHERE d.delivery_id = @delivery_id AND d.lease_token = @lease_token
      AND d.state = 'pending' AND d.lease_until > now()
      AND (d.subject IS NULL OR NOT EXISTS (
        SELECT 1 FROM github_webhook_deliveries o
        WHERE o.subject = d.subject AND o.delivery_id <> d.delivery_id
          AND (o.seq > d.seq OR (o.state = 'pending' AND o.lease_until >= now()))
      ))
)::boolean AS confirmed;

-- tenantpredicate:exempt
-- name: ExtendWebhookDeliveryLease :execrows
-- Renews the lease of a delivery still being processed. 0 rows: the claim was lost.
UPDATE github_webhook_deliveries
SET lease_until = now() + make_interval(secs => @lease_seconds::double precision)
WHERE delivery_id = @delivery_id AND lease_token = @lease_token AND state = 'pending';

-- tenantpredicate:exempt
-- name: CompleteWebhookDelivery :execrows
-- Marks a claimed delivery processed and drops its payload. 0 rows: the claim was lost.
UPDATE github_webhook_deliveries
SET state = 'completed', completed_at = now(), payload = NULL, lease_until = NULL, lease_token = NULL, last_error = ''
WHERE delivery_id = @delivery_id AND lease_token = @lease_token AND state = 'pending';

-- tenantpredicate:exempt
-- name: RetryWebhookDelivery :execrows
-- Records a failed attempt and when to try again, and releases the lease.
UPDATE github_webhook_deliveries
SET next_attempt_at = @next_attempt_at, last_error = @last_error, lease_until = NULL, lease_token = NULL
WHERE delivery_id = @delivery_id AND lease_token = @lease_token AND state = 'pending';

-- tenantpredicate:exempt
-- name: ReleaseWebhookDelivery :execrows
-- Gives a claimed delivery back without counting the attempt: the server shut down
-- before the delivery was done.
UPDATE github_webhook_deliveries
SET attempts = GREATEST(attempts - 1, 0), next_attempt_at = now(), lease_until = NULL, lease_token = NULL
WHERE delivery_id = @delivery_id AND lease_token = @lease_token AND state = 'pending';

-- tenantpredicate:exempt
-- name: BuryWebhookDelivery :execrows
-- Gives up on a delivery: it stays dead, with its payload and error, until someone looks.
UPDATE github_webhook_deliveries
SET state = 'dead', last_error = @last_error, lease_until = NULL, lease_token = NULL
WHERE delivery_id = @delivery_id AND lease_token = @lease_token AND state = 'pending';

-- tenantpredicate:exempt
-- name: CountWebhookInbox :one
-- The gauges of the inbox.
SELECT count(*) FILTER (WHERE state = 'pending')::bigint AS pending,
       count(*) FILTER (WHERE state = 'dead')::bigint AS dead,
       COALESCE(EXTRACT(EPOCH FROM now() - min(received_at) FILTER (WHERE state = 'pending')), 0)::double precision AS oldest_pending_age_seconds
FROM github_webhook_deliveries
WHERE state IN ('pending', 'dead');
