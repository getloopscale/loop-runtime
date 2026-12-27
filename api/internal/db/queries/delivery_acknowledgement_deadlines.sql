-- queries/delivery_acknowledgement_deadlines.sql: the delivery deadline, before the cell's
-- acknowledgement (#1481). The count is written by delivery_observe_cell;
-- the failure is a call to the migration's function.

-- name: DeliveryAcknowledgementDeadline :one
-- Request pool: the delivery deadline of the environment's operation in flight. counted is
-- whether a report of the cell was counted for the operation; decidable holds while the
-- cell is observed, the deadline was counted in its current session and the command is not
-- acknowledged.
SELECT e.inflight_operation_id,
    (d.operation_id IS NOT NULL)::boolean AS counted,
    COALESCE((EXTRACT(EPOCH FROM d.consumed) * 1000000)::bigint, 0)::bigint AS consumed_us,
    COALESCE(d.counted_seq, 0)::bigint AS counted_seq,
    COALESCE(c.state = 'acknowledged', false)::boolean AS acknowledged,
    (o.cell_id IS NOT NULL
     AND o.seen_at >= GREATEST(clock_timestamp(), o.clock_high_water) - o.observation_timeout
     AND d.counted_session IS NOT DISTINCT FROM o.observation_session
     AND d.operation_id IS NOT NULL
     AND c.state IS DISTINCT FROM 'acknowledged')::boolean AS decidable
FROM delivery_environments e
LEFT JOIN delivery_operations op
  ON op.environment_uid = e.environment_uid AND op.operation_id = e.inflight_operation_id
LEFT JOIN delivery_revisions r ON r.environment_uid = op.environment_uid AND r.revision = op.revision
LEFT JOIN delivery_commands c
  ON c.environment_uid = r.environment_uid AND c.cell_id = r.cell_id AND c.placement_epoch = r.placement_epoch
 AND c.revision = r.revision AND c.kind = 'apply'
LEFT JOIN delivery_acknowledgement_deadlines d
  ON d.environment_uid = e.environment_uid AND d.operation_id = e.inflight_operation_id
LEFT JOIN delivery_cell_observations o ON o.cell_id = r.cell_id
WHERE e.tenant_id = @tenant_id AND e.environment_uid = @environment_uid;

-- tenantpredicate:exempt
-- name: FailDeliveryOnDeliveryDeadline :one
-- Worker pool, across tenants: ends the operation by its delivery deadline, or says why
-- not. Raises LD001, LD006, LD020, LD030, LD035 (outside READ COMMITTED, 000113), LD036 or
-- LD037 (the deploy's release, 000114) or LD039.
SELECT f.outcome::text AS outcome, f.operation_id::uuid AS operation_id, f.revision::bigint AS revision,
    f.reason::text AS reason
FROM delivery_fail_on_delivery_deadline(@environment_uid::uuid, @operation_id::uuid, @budget_seconds::float8)
    AS f(outcome, operation_id, revision, reason);
