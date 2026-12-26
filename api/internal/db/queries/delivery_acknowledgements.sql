-- queries/delivery_acknowledgements.sql: acknowledgements and statuses of the delivery
-- outbox (migrations 000093 and 000103, #1094). The writes are calls to the migration's functions, on
-- the worker pool that serves the cells' agents, bound to the cell the agent authenticated
-- as; each returns its outcome.

-- tenantpredicate:exempt
-- name: AcknowledgeDeliveryCommand :one
SELECT delivery_acknowledge_command(@cell_id::text, @id::uuid, @claim_id::uuid, @resource_uid::text,
    @generation::bigint, @snapshot_digest::text)::text AS outcome;

-- tenantpredicate:exempt
-- name: ReportDeliveryStatus :one
SELECT delivery_report_status(@cell_id::text, @environment_uid::uuid, @version::bigint,
    @resource_uid::text, @epoch::bigint, @revision::bigint, @generation::bigint, @observed_generation::bigint,
    @ready::boolean, @snapshot_digest::text, @session_id::uuid, @report_seq::bigint,
    @components::jsonb)::text AS outcome;

-- tenantpredicate:exempt
-- name: ObserveDeliveryCell :one
-- Worker pool: opens one report of the cell's observation session (migration 000105).
SELECT delivery_observe_cell(@cell_id::text, @session_id::uuid, @report_seq::bigint,
    @observation_timeout_seconds::float8)::text AS outcome;

-- tenantpredicate:exempt
-- name: ReportDeliveryUnobservable :one
-- Worker pool: the agent could not observe the environment in this report (migration 000105).
SELECT delivery_report_unobservable(@cell_id::text, @environment_uid::uuid, @session_id::uuid,
    @report_seq::bigint, @reason::text)::text AS outcome;

-- name: DeliveryCellObservation :one
-- The cell's observation (migration 000105): its session, latest report, and whether the
-- latest message of that report is within the session's observation timeout by the
-- cell's clock (the database's, never behind what the cell's row recorded, 000107). A
-- reader records nothing: a silence only a reader saw is not kept, and a decision reads
-- the clock again under the cell's row.
SELECT o.cell_id, o.observation_session, o.report_seq, o.reported_at,
    (o.seen_at >= GREATEST(clock_timestamp(), o.clock_high_water) - o.observation_timeout)::boolean AS available
FROM delivery_cell_observations o
WHERE o.cell_id = @cell_id;

-- name: DeliveryProgressDeadline :one
-- Request pool: the progress deadline of the environment's operation in flight in its cell
-- (migration 000105): decidable when the cell is observed and its current session counted
-- the environment's full status for that operation, with no report since that it could
-- not be observed. observation_age_us is the time since
-- the cell's latest message, 0 when the clock is behind it; observed is whether the cell
-- ever reported.
SELECT e.inflight_operation_id, s.progress_operation_id,
    (EXTRACT(EPOCH FROM s.progress_consumed) * 1000000)::bigint AS consumed_us,
    s.progress_counted_seq,
    (o.cell_id IS NOT NULL)::boolean AS observed,
    COALESCE((EXTRACT(EPOCH FROM GREATEST(GREATEST(clock_timestamp(), o.clock_high_water) - o.seen_at, interval '0')) * 1000000)::bigint, 0)::bigint AS observation_age_us,
    COALESCE((EXTRACT(EPOCH FROM o.observation_timeout) * 1000000)::bigint, 0)::bigint AS observation_timeout_us,
    (o.cell_id IS NOT NULL
     AND o.seen_at >= GREATEST(clock_timestamp(), o.clock_high_water) - o.observation_timeout
     AND s.progress_counted_session IS NOT DISTINCT FROM o.observation_session
     AND s.progress_counted_at IS NOT NULL
     AND s.progress_operation_id IS NOT DISTINCT FROM e.inflight_operation_id)::boolean AS decidable
FROM delivery_environments e
JOIN delivery_cell_states s ON s.environment_uid = e.environment_uid AND s.cell_id = e.cell_id
LEFT JOIN delivery_cell_observations o ON o.cell_id = s.cell_id
WHERE e.tenant_id = @tenant_id AND e.environment_uid = @environment_uid;

-- tenantpredicate:exempt
-- name: DeliveryStatusVersions :one
SELECT delivery_status_versions(@cell_id::text, @environment_uids::uuid[])::bigint[] AS versions;

-- tenantpredicate:exempt
-- name: DeliveryCandidateOutcomes :many
SELECT o.outcome::text AS outcome, o.active_revision::bigint AS active_revision
FROM delivery_candidate_outcomes(@cell_id::text, @environment_uids::uuid[], @placement_epochs::bigint[],
    @revisions::bigint[]) AS o;

-- name: DeliveryCellStatesOfEnvironment :many
-- Request pool: what each cell acknowledged and last reported for the environment.
SELECT * FROM delivery_cell_states
WHERE tenant_id = @tenant_id AND environment_uid = @environment_uid
ORDER BY cell_id;
