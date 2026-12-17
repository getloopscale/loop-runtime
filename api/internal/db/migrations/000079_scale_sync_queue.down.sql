-- Drops the scale sync queue. A scale still waiting in it reaches its app only
-- with the next deploy or a new scale request.

BEGIN;

DROP TABLE IF EXISTS scale_sync_queue;

COMMIT;
