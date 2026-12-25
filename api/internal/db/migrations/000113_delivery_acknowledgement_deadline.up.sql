-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- The delivery deadline: the time an operation's command waits for its cell's
-- acknowledgement (#1481, #1094 part (d), plan section 4.5; formal/delivery/CellDeadlines.tla,
-- DeliveryCount and FailDelivery).
--
-- Before the acknowledgement the API holds no status of the environment, so the cell's own
-- reports are what show it observed. Each report of a cell (delivery_observe_cell) counts,
-- for every operation in flight of the cell whose apply command is not acknowledged, the
-- slice of time since the report it counted before, under the progress deadline's rules:
--   - only a report the session takes counts (newer than the last one, CheckDeliverySeq);
--   - a report that opens a session is a new reference and gives no credit for the gap
--     (CheckDeliverySession, DeliveryNewReference), so time the cell was not observed is
--     never charged;
--   - the first report after the command was recorded is its reference, so no report taken
--     before it counts (CheckDeliveryIssue);
--   - nothing counts once the command is acknowledged or the operation ended
--     (CheckDeliveryCountUnacked, CheckDeliveryCountOpen).
-- The instant of a report is the cell's clock of 000107, which never goes back.
--
-- delivery_fail_on_delivery_deadline ends an operation whose delivery deadline is spent:
-- only while the cell is observed and the deadline was counted in its current session
-- (CheckDeliveryObserved; the session holds by construction, since every report that opens
-- a session counts in the same transaction), only before the acknowledgement (CheckDeliveryUnacked), only once
-- the time counted reaches the budget (CheckDeliverySpent). The same step takes the command
-- out of delivery, so no claim acknowledges an operation that failed
-- (NoAckAfterDeliveryFailure). It records the terminal through delivery_finish_operation
-- (000106) with DELIVERY_TIMEOUT. It answers in the form of the other decisions (outcome,
-- operation, revision, reason).
--
-- Lock order. The count holds the cell's observation row (delivery_observe_cell) and then
-- writes the cell's deadline rows; nothing else writes them. The failure locks the
-- environment's row, then the command (as delivery_record_revision and delivery_cancel do;
-- the acknowledgement takes the command and then the cell's state, never the environment),
-- then the cell's observation row, and reads the deadline row under it. The deadline rows
-- reference the revision, not the operation, so the count never waits on the operation's
-- row, which delivery_finish_operation locks FOR UPDATE. The first count of an operation
-- takes FOR KEY SHARE on the environment's row through the foreign key, which no FOR NO KEY
-- UPDATE holder waits on.
--
-- A command the agent failed or a diverged read-back blocked is never acknowledged, so
-- its operation still ends by the deadline; the failure takes out of delivery only a
-- command still pending and leaves any other as the agent left it.
--
-- Errors as in 000092, 000106 and 000107. New:
--   LD035 the operation's revision has no apply command for its cell

BEGIN;

CREATE TABLE delivery_acknowledgement_deadlines (
    environment_uid UUID        NOT NULL,
    operation_id    UUID        NOT NULL,
    tenant_id       TEXT        NOT NULL,
    cell_id         TEXT        NOT NULL,
    -- The observed time counted before the acknowledgement.
    consumed        INTERVAL    NOT NULL DEFAULT interval '0' CHECK (consumed >= interval '0'),
    -- The last report counted: the cell's observation session, the report and its instant.
    counted_session BIGINT      NOT NULL CHECK (counted_session >= 1),
    counted_seq     BIGINT      NOT NULL CHECK (counted_seq >= 1),
    counted_at      TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (environment_uid, operation_id),
    CONSTRAINT delivery_acknowledgement_deadlines_operation
        FOREIGN KEY (environment_uid, operation_id) REFERENCES delivery_revisions (environment_uid, operation_id)
        ON DELETE RESTRICT,
    CONSTRAINT delivery_acknowledgement_deadlines_environment
        FOREIGN KEY (environment_uid, tenant_id) REFERENCES delivery_environments (environment_uid, tenant_id)
        ON DELETE RESTRICT
);
CREATE INDEX delivery_acknowledgement_deadlines_cell ON delivery_acknowledgement_deadlines (cell_id);

ALTER TABLE delivery_acknowledgement_deadlines ENABLE ROW LEVEL SECURITY;
ALTER TABLE delivery_acknowledgement_deadlines FORCE ROW LEVEL SECURITY;
CREATE POLICY delivery_acknowledgement_deadlines_tenant_isolation ON delivery_acknowledgement_deadlines
    USING      (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
CREATE POLICY delivery_acknowledgement_deadlines_worker_functions ON delivery_acknowledgement_deadlines TO CURRENT_USER
    USING (session_user = 'loop_runtime_worker') WITH CHECK (session_user = 'loop_runtime_worker');

-- Counts one report of the cell, taken at p_at in observation session p_session, for every
-- operation in flight of the cell whose apply command is not acknowledged. A report of the
-- session the deadline last counted in adds the time since that one; a report of another
-- session (one that opened a session) is a new reference. The caller holds the cell's
-- observation row and calls it only for a report the session took or opened, so no report
-- counts twice and none older than the last one counts.
CREATE FUNCTION delivery_count_acknowledgement_deadlines(p_cell_id TEXT, p_session BIGINT, p_report_seq BIGINT,
    p_at TIMESTAMPTZ)
RETURNS VOID
LANGUAGE sql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    INSERT INTO public.delivery_acknowledgement_deadlines AS d (environment_uid, operation_id, tenant_id, cell_id,
        consumed, counted_session, counted_seq, counted_at)
    SELECT e.environment_uid, e.inflight_operation_id, e.tenant_id, p_cell_id, interval '0', p_session, p_report_seq, p_at
    FROM public.delivery_environments e
    JOIN public.delivery_operations o
      ON o.environment_uid = e.environment_uid AND o.operation_id = e.inflight_operation_id
    JOIN public.delivery_revisions r ON r.environment_uid = o.environment_uid AND r.revision = o.revision
    JOIN public.delivery_commands c
      ON c.environment_uid = r.environment_uid AND c.cell_id = r.cell_id AND c.placement_epoch = r.placement_epoch
     AND c.revision = r.revision AND c.kind = 'apply'
    WHERE e.cell_id = p_cell_id AND r.cell_id = p_cell_id AND c.state <> 'acknowledged'
    ON CONFLICT (environment_uid, operation_id) DO UPDATE
    SET consumed = d.consumed + CASE WHEN d.counted_session = EXCLUDED.counted_session
                                     THEN GREATEST(EXCLUDED.counted_at - d.counted_at, interval '0')
                                     ELSE interval '0' END,
        counted_session = EXCLUDED.counted_session, counted_seq = EXCLUDED.counted_seq,
        counted_at = GREATEST(d.counted_at, EXCLUDED.counted_at)
$$;

-- delivery_observe_cell of 000107, which also counts the report for the delivery deadline:
-- a report the session takes continues the count, one that opens a session is a new
-- reference, and an unchanged or stale report counts nothing.
CREATE OR REPLACE FUNCTION delivery_observe_cell(p_cell_id TEXT, p_session_id UUID, p_report_seq BIGINT,
    p_observation_timeout_seconds FLOAT8)
RETURNS TEXT
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
    obs public.delivery_cell_observations;
    now_ TIMESTAMPTZ;
    silent BOOLEAN;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_observe_cell');
    IF num_nulls(p_cell_id, p_session_id, p_report_seq, p_observation_timeout_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_observe_cell takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_report_seq < 1 OR p_observation_timeout_seconds <= 0 OR p_observation_timeout_seconds > 86400 THEN
        RAISE EXCEPTION 'delivery_observe_cell: report % must be at least 1 and the timeout % s above 0 and at most a day',
            p_report_seq, p_observation_timeout_seconds USING ERRCODE = 'LD006';
    END IF;
    -- The cell's first report. Of two first reports at once one inserts, and the other
    -- waits for it and goes on below with the row it wrote. One instant for every column,
    -- so the row holds clock_high_water >= seen_at >= reported_at.
    now_ := clock_timestamp();
    INSERT INTO public.delivery_cell_observations AS o (cell_id, session_id, observation_session,
        report_seq, session_first_seq, reported_at, seen_at, clock_high_water, observation_timeout, updated_at)
    VALUES (p_cell_id, p_session_id, 1, p_report_seq, p_report_seq, now_, now_, now_,
        make_interval(secs => p_observation_timeout_seconds), now_)
    ON CONFLICT (cell_id) DO NOTHING
    RETURNING * INTO obs;
    IF FOUND THEN
        INSERT INTO public.delivery_cell_observation_sessions (cell_id, session_id, observation_session, opened_at)
        VALUES (p_cell_id, p_session_id, 1, obs.reported_at);
        PERFORM public.delivery_count_acknowledgement_deadlines(p_cell_id, 1, p_report_seq, now_);
        RETURN 'opened';
    END IF;
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = p_cell_id FOR UPDATE;
    -- The cell's clock never goes back: a clock behind the highest instant the cell's row
    -- recorded reads that instant, so a silence a decision saw stays seen.
    now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
    silent := obs.seen_at < now_ - obs.observation_timeout;
    UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = p_cell_id;
    IF obs.session_id = p_session_id THEN
        IF p_report_seq < obs.report_seq THEN
            RETURN 'stale';
        ELSIF p_report_seq = obs.report_seq THEN
            RETURN 'unchanged';
        END IF;
        UPDATE public.delivery_cell_observations o
        SET observation_session = CASE WHEN silent THEN o.observation_session + 1 ELSE o.observation_session END,
            observation_timeout = CASE WHEN silent THEN make_interval(secs => p_observation_timeout_seconds)
                ELSE o.observation_timeout END,
            session_first_seq = CASE WHEN silent THEN p_report_seq ELSE o.session_first_seq END,
            report_seq = p_report_seq, reported_at = now_, seen_at = now_,
            updated_at = clock_timestamp()
        WHERE o.cell_id = p_cell_id;
        PERFORM public.delivery_count_acknowledgement_deadlines(p_cell_id,
            CASE WHEN silent THEN obs.observation_session + 1 ELSE obs.observation_session END,
            p_report_seq, now_);
        IF silent THEN
            RETURN 'opened';
        END IF;
        RETURN 'taken';
    END IF;
    IF EXISTS (SELECT 1 FROM public.delivery_cell_observation_sessions s
               WHERE s.cell_id = p_cell_id AND s.session_id = p_session_id) THEN
        RETURN 'stale';
    END IF;
    UPDATE public.delivery_cell_observations o
    SET session_id = p_session_id, observation_session = o.observation_session + 1,
        session_first_seq = p_report_seq,
        observation_timeout = make_interval(secs => p_observation_timeout_seconds),
        report_seq = p_report_seq, reported_at = now_, seen_at = now_,
        updated_at = clock_timestamp()
    WHERE o.cell_id = p_cell_id;
    INSERT INTO public.delivery_cell_observation_sessions (cell_id, session_id, observation_session, opened_at)
    VALUES (p_cell_id, p_session_id, obs.observation_session + 1, now_);
    PERFORM public.delivery_count_acknowledgement_deadlines(p_cell_id, obs.observation_session + 1, p_report_seq,
        now_);
    RETURN 'opened';
END
$$;

-- Ends the operation by its delivery deadline (CellDeadlines.tla FailDelivery), with a
-- budget above 0 and at most a day. Outcomes, with the operation, its revision and a reason:
--   failed                  the deadline is spent: the operation failed with DELIVERY_TIMEOUT
--                           and its command left delivery;
--   within_deadline         the time counted is below the budget;
--   acknowledged            the cell acknowledged the command: the delivery deadline is over;
--   observation_unavailable the cell is not observed, or no report of its current session
--                           was counted since the command;
--   stale                   the operation already ended.
CREATE FUNCTION delivery_fail_on_delivery_deadline(p_environment_uid UUID, p_operation_id UUID,
    p_delivery_budget_seconds FLOAT8)
RETURNS TABLE (outcome TEXT, operation_id UUID, revision BIGINT, reason TEXT)
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
#variable_conflict use_column
DECLARE
    env public.delivery_environments;
    op  public.delivery_operations;
    rev public.delivery_revisions;
    cmd public.delivery_commands;
    obs public.delivery_cell_observations;
    d   public.delivery_acknowledgement_deadlines;
    now_ TIMESTAMPTZ;
    budget INTERVAL;
    why TEXT;
BEGIN
    PERFORM public.delivery_worker_call_alone('delivery_fail_on_delivery_deadline');
    IF num_nulls(p_environment_uid, p_operation_id, p_delivery_budget_seconds) > 0 THEN
        RAISE EXCEPTION 'delivery_fail_on_delivery_deadline takes no NULL argument' USING ERRCODE = 'LD006';
    END IF;
    IF p_delivery_budget_seconds <= 0 OR p_delivery_budget_seconds > 86400 THEN
        RAISE EXCEPTION 'delivery_fail_on_delivery_deadline: the budget % s must be above 0 and at most a day',
            p_delivery_budget_seconds USING ERRCODE = 'LD006';
    END IF;
    budget := make_interval(secs => p_delivery_budget_seconds);
    SELECT * INTO env FROM public.delivery_environments e WHERE e.environment_uid = p_environment_uid
    FOR NO KEY UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'delivery environment % is unknown', p_environment_uid USING ERRCODE = 'LD001';
    END IF;
    IF env.recovery_mode <> 'serving' THEN
        RAISE EXCEPTION 'delivery environment % is in %: no decision until recovery ends', p_environment_uid, env.recovery_mode
            USING ERRCODE = 'LD020';
    END IF;
    SELECT * INTO op FROM public.delivery_operations o
    WHERE o.environment_uid = p_environment_uid AND o.operation_id = p_operation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'operation % is unknown to environment %', p_operation_id, p_environment_uid
            USING ERRCODE = 'LD030';
    END IF;
    IF op.state <> 'in_flight' THEN
        RETURN QUERY SELECT 'stale'::text, op.operation_id, op.revision, format('the operation ended as %s', op.state);
        RETURN;
    END IF;
    SELECT * INTO rev FROM public.delivery_revisions r
    WHERE r.environment_uid = op.environment_uid AND r.revision = op.revision;
    SELECT * INTO cmd FROM public.delivery_commands c
    WHERE c.environment_uid = rev.environment_uid AND c.cell_id = rev.cell_id AND c.placement_epoch = rev.placement_epoch
      AND c.revision = rev.revision AND c.kind = 'apply'
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'revision % of environment % has no apply command for cell %', rev.revision,
            p_environment_uid, rev.cell_id USING ERRCODE = 'LD035';
    END IF;
    IF cmd.state = 'acknowledged' THEN
        RETURN QUERY SELECT 'acknowledged'::text, op.operation_id, op.revision,
            format('cell %s acknowledged revision %s', rev.cell_id, rev.revision);
        RETURN;
    END IF;
    -- The cell's row is held while the failure judges it, as in delivery_decide (#1517,
    -- #1518), and the deadline's row, which only a report of the cell writes under it, is
    -- read after.
    SELECT * INTO obs FROM public.delivery_cell_observations o WHERE o.cell_id = rev.cell_id FOR UPDATE;
    IF FOUND THEN
        now_ := GREATEST(clock_timestamp(), obs.clock_high_water);
        UPDATE public.delivery_cell_observations o SET clock_high_water = now_ WHERE o.cell_id = obs.cell_id;
    END IF;
    IF obs.cell_id IS NULL OR obs.seen_at < now_ - obs.observation_timeout THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            format('cell %s is not observed', rev.cell_id);
        RETURN;
    END IF;
    SELECT * INTO d FROM public.delivery_acknowledgement_deadlines a
    WHERE a.environment_uid = op.environment_uid AND a.operation_id = op.operation_id;
    -- Every report of the session counts every operation of the cell not acknowledged, so a
    -- deadline row is of the cell's current session once any report of it was taken.
    IF d.environment_uid IS NULL THEN
        RETURN QUERY SELECT 'observation_unavailable'::text, op.operation_id, op.revision,
            format('no report of observation session %s of cell %s was taken since the command',
                obs.observation_session, rev.cell_id);
        RETURN;
    END IF;
    IF d.consumed < budget THEN
        RETURN QUERY SELECT 'within_deadline'::text, op.operation_id, op.revision,
            format('%s of %s counted', d.consumed, budget);
        RETURN;
    END IF;
    why := format('cell %s did not acknowledge revision %s within %s of observed time', rev.cell_id, rev.revision, budget);
    UPDATE public.delivery_commands c
    SET state = 'failed', completed_at = clock_timestamp(), updated_at = clock_timestamp(), last_error = why
    WHERE c.id = cmd.id AND c.state = 'pending';
    PERFORM public.delivery_finish_operation(env.tenant_id, env.environment_uid, op.operation_id, op.revision,
        'failed', 'DELIVERY_TIMEOUT', why);
    RETURN QUERY SELECT 'failed'::text, op.operation_id, op.revision, why;
END
$$;

-- The default privileges of the schema grant every new table to the serving roles; the
-- grants here take that back first. Only the functions write the deadlines; the request
-- pool reads them under the tenant's row security.
REVOKE ALL ON delivery_acknowledgement_deadlines FROM PUBLIC;
REVOKE ALL ON delivery_acknowledgement_deadlines FROM loop_runtime_worker;
REVOKE ALL ON FUNCTION delivery_count_acknowledgement_deadlines(TEXT, BIGINT, BIGINT, TIMESTAMPTZ),
    delivery_fail_on_delivery_deadline(UUID, UUID, FLOAT8)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delivery_fail_on_delivery_deadline(UUID, UUID, FLOAT8) TO loop_runtime_worker;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_console') THEN
        EXECUTE 'REVOKE ALL ON delivery_acknowledgement_deadlines FROM loop_console';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'loop_runtime_api') THEN
        EXECUTE 'REVOKE ALL ON delivery_acknowledgement_deadlines FROM loop_runtime_api';
        EXECUTE 'GRANT SELECT ON delivery_acknowledgement_deadlines TO loop_runtime_api';
    END IF;
END
$$;

COMMIT;
