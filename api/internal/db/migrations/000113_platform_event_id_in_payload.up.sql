-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Every platform event carries its own id in its payload: event_id, the row's id in decimal,
-- as a JSON string. The console delivers the payload as the webhook body and forwards
-- event_id as the X-LoopScale-Event-Id header, so a receiver counts one event once across the
-- retries of a delivery and across its deliveries to several webhooks. The Idempotency-Key the
-- console sends names one delivery, so it differs between two webhooks of the same event.
--
-- A trigger stamps it, before the row is written, from the id the column default has already
-- drawn from the sequence. Every writer gets it the same way, with no second write: the API's
-- InsertPlatformEvent, delivery_finish_operation (000106), the workflow run functions (000109)
-- and any writer added later. A payload that names an event_id of its own gets the row's, and
-- a write of the payload that drops or changes it gets the row's back, so the field always
-- names its row. The console's drain writes only drained_at, which fires nothing.
--
-- Rows written before this migration are left as they are and carry no event_id: the console
-- has already copied the drained ones into their deliveries, and it sends the header only for a
-- payload that names one.

BEGIN;

CREATE FUNCTION platform_events_stamp_event_id() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $$
BEGIN
    NEW.payload := NEW.payload || jsonb_build_object('event_id', NEW.id::text);
    RETURN NEW;
END;
$$;

CREATE TRIGGER platform_events_event_id
    BEFORE INSERT OR UPDATE OF id, payload ON platform_events
    FOR EACH ROW EXECUTE FUNCTION platform_events_stamp_event_id();

COMMIT;
