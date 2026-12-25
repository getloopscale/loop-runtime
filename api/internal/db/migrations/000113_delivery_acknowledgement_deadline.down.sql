-- SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
-- Copyright 2025-2026 The LoopRuntime Authors

-- Takes back the delivery deadline: it goes, and delivery_observe_cell gets 000107's
-- body again. An operation the delivery deadline failed stays failed: its terminal is
-- 000106's.
BEGIN;

DROP FUNCTION delivery_fail_on_delivery_deadline(UUID, UUID, FLOAT8);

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
    RETURN 'opened';
END
$$;

DROP FUNCTION delivery_count_acknowledgement_deadlines(TEXT, BIGINT, BIGINT, TIMESTAMPTZ);
DROP TABLE delivery_acknowledgement_deadlines;

COMMIT;
