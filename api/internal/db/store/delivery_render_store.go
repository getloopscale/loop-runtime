// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The render of a starting operation (migration delivery_configuration_operations), on the worker pool, across
// tenants. The decision worker lists the environments whose operation is starting, reads
// what to render, and records the render, or fails it, each write alone in a READ
// COMMITTED transaction of its own (InDeliveryWorkerTransaction). The checks are the
// database functions'.

// maxRenderReasonBytes is the bound the terminal transition holds a reason to.
const maxRenderReasonBytes = 1024

// EnvironmentsToRender lists, across tenants, the serving environments whose operation is
// starting, in UUID order after after ("" for the first), at most limit.
func (o *PostgresDeliveryOutbox) EnvironmentsToRender(ctx context.Context, after string, limit int) ([]string, error) {
	from := pgtype.UUID{Valid: true}
	if after != "" {
		var err error
		if from, err = parseDeliveryUUID("environment", after); err != nil {
			return nil, err
		}
	}
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("delivery outbox: environments to render: a limit of %d is not 1 to 1000: %w", limit, ports.ErrDeliveryInvalidRequest)
	}
	rows, err := generated.New().DeliveryEnvironmentsToRender(ctx, db.Generated(o.DB), generated.DeliveryEnvironmentsToRenderParams{
		After: from, Batch: int32(limit), //nolint:gosec // bounded above
	})
	if err != nil {
		return nil, deliveryError("environments to render", err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, pgtypeUUIDToString(r))
	}
	return out, nil
}

// RenderInput reads what the environment's starting operation renders. ok is false when no
// operation of the environment is starting.
func (o *PostgresDeliveryOutbox) RenderInput(ctx context.Context, environmentUID string) (ports.DeliveryRenderInput, bool, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryRenderInput{}, false, err
	}
	what := "render input of environment " + environmentUID
	rows, err := generated.New().DeliveryRenderInput(ctx, db.Generated(o.DB), envUID)
	if err != nil {
		return ports.DeliveryRenderInput{}, false, deliveryError(what, err)
	}
	if len(rows) == 0 {
		return ports.DeliveryRenderInput{}, false, nil
	}
	if len(rows) > 1 {
		return ports.DeliveryRenderInput{}, false, fmt.Errorf("delivery outbox: %s: %d operations are starting", what, len(rows))
	}
	r := rows[0]
	var changes []struct {
		Kind          ports.DeliveryOperationKind `json:"kind"`
		OperationID   string                      `json:"operation_id"`
		Configuration json.RawMessage             `json:"configuration"`
	}
	if err := json.Unmarshal(r.Configurations, &changes); err != nil {
		return ports.DeliveryRenderInput{}, false, fmt.Errorf("delivery outbox: %s: read the configurations: %w", what, err)
	}
	in := ports.DeliveryRenderInput{
		TenantID: r.TenantID, EnvironmentUID: environmentUID, OperationID: pgtypeUUIDToString(r.OperationID),
		OperationKind: ports.DeliveryOperationKind(r.OperationKind), ReleaseID: r.ReleaseID,
		Changes: json.RawMessage(r.Changes), StartingAt: r.StartingAt.Time,
		StartedFor:     time.Duration(r.StartedFor * float64(time.Second)),
		Configurations: make([]ports.DeliveryConfigurationChange, 0, len(changes)),
	}
	for _, c := range changes {
		in.Configurations = append(in.Configurations, ports.DeliveryConfigurationChange{
			Kind: c.Kind, OperationID: c.OperationID, Configuration: c.Configuration,
		})
	}
	return in, true, nil
}

// renderOutcomes are the outcomes delivery_render_operation answers.
var renderOutcomes = map[string]ports.DeliveryRenderOutcome{
	"rendered": ports.DeliveryRenderRendered, "replayed": ports.DeliveryRenderReplayed,
	"changed": ports.DeliveryRenderChanged, "not_starting": ports.DeliveryRenderNotStarting,
}

// RecordRender records the snapshot rendered for the starting operation, with the changes
// it carries as RenderInput gave them, and returns what that did and the revision.
func (o *PostgresDeliveryOutbox) RecordRender(ctx context.Context, in ports.DeliveryRenderInput, snapshot []byte) (ports.DeliveryRenderOutcome, int64, error) {
	envUID, err := parseDeliveryUUID("environment", in.EnvironmentUID)
	if err != nil {
		return "", 0, err
	}
	opID, err := parseDeliveryUUID("operation", in.OperationID)
	if err != nil {
		return "", 0, err
	}
	what := fmt.Sprintf("render of operation %s of environment %s", in.OperationID, in.EnvironmentUID)
	if len(snapshot) == 0 || len(in.Changes) == 0 {
		return "", 0, fmt.Errorf("delivery outbox: %s: an empty snapshot or no changes: %w", what, ports.ErrDeliveryInvalidRequest)
	}
	pool, err := o.ownPool("record a render")
	if err != nil {
		return "", 0, err
	}
	row, err := InDeliveryWorkerTransaction(ctx, pool, func(tx pgx.Tx) (generated.RenderDeliveryOperationRow, error) {
		return generated.New().RenderDeliveryOperation(ctx, tx, generated.RenderDeliveryOperationParams{
			EnvironmentUid: envUID, OperationID: opID, Changes: []byte(in.Changes), Snapshot: snapshot,
		})
	})
	if err != nil {
		return "", 0, deliveryError(what, err)
	}
	outcome, ok := renderOutcomes[row.Outcome]
	if !ok {
		return "", 0, fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, row.Outcome)
	}
	return outcome, row.Revision, nil
}

// FailRender fails the starting operation whose render, with the changes RenderInput gave,
// cannot be made: MANIFEST_RENDER_FAILED and reason, cut to the bytes the database holds.
// The outcome is DeliveryRenderFailed when the operation ended, DeliveryRenderChanged when
// its changes moved since they were read (render again), or DeliveryRenderNotStarting.
func (o *PostgresDeliveryOutbox) FailRender(ctx context.Context, in ports.DeliveryRenderInput, reason string) (ports.DeliveryRenderOutcome, error) {
	envUID, err := parseDeliveryUUID("environment", in.EnvironmentUID)
	if err != nil {
		return "", err
	}
	opID, err := parseDeliveryUUID("operation", in.OperationID)
	if err != nil {
		return "", err
	}
	what := fmt.Sprintf("failed render of operation %s of environment %s", in.OperationID, in.EnvironmentUID)
	if len(in.Changes) == 0 {
		return "", fmt.Errorf("delivery outbox: %s: no changes: %w", what, ports.ErrDeliveryInvalidRequest)
	}
	pool, err := o.ownPool("fail a render")
	if err != nil {
		return "", err
	}
	reason = cutUTF8(reason, maxRenderReasonBytes)
	row, err := InDeliveryWorkerTransaction(ctx, pool, func(tx pgx.Tx) (generated.FailDeliveryRenderRow, error) {
		return generated.New().FailDeliveryRender(ctx, tx, generated.FailDeliveryRenderParams{
			EnvironmentUid: envUID, OperationID: opID, Changes: []byte(in.Changes), Reason: reason,
		})
	})
	if err != nil {
		return "", deliveryError(what, err)
	}
	switch row.Outcome {
	case "finished", "replayed":
		return ports.DeliveryRenderFailed, nil
	case "changed":
		return ports.DeliveryRenderChanged, nil
	case "not_starting":
		return ports.DeliveryRenderNotStarting, nil
	}
	return "", fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, row.Outcome)
}

// cutUTF8 cuts s to at most n bytes without splitting a character, and drops the NUL bytes
// text in the database cannot hold.
func cutUTF8(s string, n int) string {
	b := make([]byte, 0, min(len(s), n))
	for _, r := range s {
		if r == 0 {
			continue
		}
		if r == utf8.RuneError {
			r = '?'
		}
		if len(b)+utf8.RuneLen(r) > n {
			break
		}
		b = utf8.AppendRune(b, r)
	}
	return string(b)
}
