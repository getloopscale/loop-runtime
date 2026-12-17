-- queries/platform_events.sql: the platform outbox (migration 000083, which made it out of
-- deploy_events). The API appends its deploy events here inside the release activation or
-- build failure transaction, and the events platform services post to /internal/v1/events
-- on the cross-tenant pool. loop-console drains it and delivers webhooks; the engine never
-- reads it.

-- name: InsertPlatformEvent :one
-- Appends an event once per (source, idempotency_key). A second append of the same pair
-- returns no row, which the caller reads as a duplicate, not an error.
INSERT INTO platform_events (
  source, idempotency_key, event_type, tenant_id, correlation_id, payload
) VALUES (
  $1, $2, $3, $4, $5, $6
)
ON CONFLICT (source, idempotency_key) DO NOTHING
RETURNING id;
