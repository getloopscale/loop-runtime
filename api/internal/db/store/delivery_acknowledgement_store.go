// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Acknowledge records the agent's reply after it wrote a claimed command and read it back
// (migration 000093, delivery_acknowledge_command; formal/delivery/AckAttempt.tla Accept and
// StatusBinding.tla Bind and Rebind). It runs only on the worker pool, as one statement the
// database commits, so what an outcome writes (a blocked command, a dropped claim) is
// durable before the agent hears of it:
//
//   - The claim must be the current, unexpired claim of a pending command of the cell, read
//     with the row held (ErrDeliveryClaimNotCurrent; an expired claim is dropped). The same
//     reply sent again after a lost response is recognised by the claim, UID and generation
//     it recorded, and succeeds without changing anything.
//   - A read-back digest other than the command's blocks the command
//     (ErrDeliveryDigestDiverged): nothing delivers it again.
//   - The first acknowledgement of the environment in the cell binds the UID it read back.
//     Later ones must name the bound UID (ErrDeliveryUIDNotBound), unless they show the
//     bound one gone in ReplacesUID: then the bound UID is retired for good, the status taken
//     from it is forgotten, and the new UID is bound. A retired UID is never bound again
//     (ErrDeliveryUIDRetired).
//
// The acknowledged key of the environment in the cell only grows.
func (o *PostgresDeliveryOutbox) Acknowledge(ctx context.Context, ack ports.DeliveryAck) error {
	id, claimID, err := parseClaim(ack.Claim)
	if err != nil {
		return err
	}
	switch {
	case ack.ResourceUID == "":
		return fmt.Errorf("delivery outbox: acknowledge: the resource UID is empty: %w", ports.ErrDeliveryInvalidRequest)
	case ack.Generation < 1:
		return fmt.Errorf("delivery outbox: acknowledge: generation %d is not a written resource's: %w", ack.Generation, ports.ErrDeliveryInvalidRequest)
	case !hexDigest.MatchString(ack.SnapshotDigest):
		return fmt.Errorf("delivery outbox: acknowledge: read-back digest %q is not a hex SHA-256: %w", ack.SnapshotDigest, ports.ErrDeliveryInvalidRequest)
	case ack.ReplacesUID != "" && ack.ReplacesUID == ack.ResourceUID:
		return fmt.Errorf("delivery outbox: acknowledge: a resource cannot replace itself: %w", ports.ErrDeliveryInvalidRequest)
	case len(ack.ResourceUID) > maxResourceUIDBytes || len(ack.ReplacesUID) > maxResourceUIDBytes:
		return fmt.Errorf("delivery outbox: acknowledge: a resource UID is above %d bytes: %w", maxResourceUIDBytes, ports.ErrDeliveryInvalidRequest)
	}
	if err := errors.Join(textTheDatabaseHolds("resource UID", ack.ResourceUID), textTheDatabaseHolds("replaced UID", ack.ReplacesUID)); err != nil {
		return err
	}
	pool, err := o.ownPool("acknowledge")
	if err != nil {
		return err
	}
	var replaces *string
	if ack.ReplacesUID != "" {
		replaces = &ack.ReplacesUID
	}
	what := fmt.Sprintf("acknowledge command %s of cell %s under claim %s", ack.Claim.CommandID, ack.Claim.CellID, ack.Claim.ClaimID)
	outcome, err := generated.New().AcknowledgeDeliveryCommand(ctx, pool, generated.AcknowledgeDeliveryCommandParams{
		CellID: ack.Claim.CellID, ID: id, ClaimID: claimID, ResourceUid: ack.ResourceUID,
		Generation: ack.Generation, SnapshotDigest: ack.SnapshotDigest, ReplacesUid: replaces,
	})
	if err != nil {
		return deliveryError(what, err)
	}
	switch outcome {
	case "acknowledged", "replayed":
		return nil
	case "not_current":
		return fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryClaimNotCurrent)
	case "not_apply":
		return fmt.Errorf("delivery outbox: %s: a retirement is confirmed by its cleanup: %w", what, ports.ErrDeliveryOperationNotSupported)
	case "diverged":
		return fmt.Errorf("delivery outbox: %s: read back %s: %w", what, ack.SnapshotDigest, ports.ErrDeliveryDigestDiverged)
	case "uid_not_bound":
		return fmt.Errorf("delivery outbox: %s: UID %s: %w", what, ack.ResourceUID, ports.ErrDeliveryUIDNotBound)
	case "uid_retired":
		return fmt.Errorf("delivery outbox: %s: UID %s: %w", what, ack.ResourceUID, ports.ErrDeliveryUIDRetired)
	}
	return fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}

// maxResourceUIDBytes bounds a resource UID (a Kubernetes UID is a 36-byte UUID), as
// migration 000095 does: a longer one could be bound and never retired, because the key
// of the retired UIDs holds it.
const maxResourceUIDBytes = 128

// ReportStatus accepts one status of an environment's EnvironmentRelease in the agent's
// cell (migration 000093, delivery_report_status), only on the worker pool, as one
// statement the database commits. It is accepted only from the bound UID, with a sequence
// above the last one accepted, for the acknowledged epoch and a key whose apply command the
// cell acknowledged under that UID with the status's digest. A status whose acknowledgement
// can still come returns ErrDeliveryStatusAheadOfAck (the agent reports it again after the
// acknowledgement); any other returns ErrDeliveryStatusStale. A status that is not accepted
// changes nothing. The function itself refuses what this method refuses before it runs,
// except a UID above 128 bytes: no table can hold one (000095), so it was never bound, and
// the function never accepts its status.
func (o *PostgresDeliveryOutbox) ReportStatus(ctx context.Context, st ports.DeliveryStatus) error {
	envUID, err := parseDeliveryUUID("environment", st.EnvironmentUID)
	if err != nil {
		return err
	}
	switch {
	case st.CellID == "" || st.ResourceUID == "":
		return fmt.Errorf("delivery outbox: report a status: the cell or the resource UID is empty: %w", ports.ErrDeliveryInvalidRequest)
	case st.Seq < 1 || st.PlacementEpoch < 1 || st.Revision < 1:
		return fmt.Errorf("delivery outbox: report a status: sequence %d, epoch %d and revision %d must be positive: %w", st.Seq, st.PlacementEpoch, st.Revision, ports.ErrDeliveryInvalidRequest)
	case !hexDigest.MatchString(st.SnapshotDigest):
		return fmt.Errorf("delivery outbox: report a status: digest %q is not a hex SHA-256: %w", st.SnapshotDigest, ports.ErrDeliveryInvalidRequest)
	case len(st.ResourceUID) > maxResourceUIDBytes:
		return fmt.Errorf("delivery outbox: report a status: the resource UID is above %d bytes: %w", maxResourceUIDBytes, ports.ErrDeliveryInvalidRequest)
	}
	if err := errors.Join(textTheDatabaseHolds("cell", st.CellID), textTheDatabaseHolds("resource UID", st.ResourceUID)); err != nil {
		return err
	}
	pool, err := o.ownPool("report a status")
	if err != nil {
		return err
	}
	what := fmt.Sprintf("status %d of UID %s for key (%d, %d) of environment %s in cell %s",
		st.Seq, st.ResourceUID, st.PlacementEpoch, st.Revision, st.EnvironmentUID, st.CellID)
	outcome, err := generated.New().ReportDeliveryStatus(ctx, pool, generated.ReportDeliveryStatusParams{
		CellID: st.CellID, EnvironmentUid: envUID, ResourceUid: st.ResourceUID, Seq: st.Seq,
		Epoch: st.PlacementEpoch, Revision: st.Revision, Generation: st.Generation,
		ObservedGeneration: st.ObservedGeneration, Ready: st.Ready, SnapshotDigest: st.SnapshotDigest,
	})
	if err != nil {
		return deliveryError(what, err)
	}
	switch outcome {
	case "accepted":
		return nil
	case "stale":
		return fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryStatusStale)
	case "ahead":
		return fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryStatusAheadOfAck)
	}
	return fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}

// CellStates returns what each cell acknowledged of the environment and last reported, on
// the request pool, scoped to the tenant.
func (o *PostgresDeliveryOutbox) CellStates(ctx context.Context, tenantID, environmentUID string) ([]ports.DeliveryCellState, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return nil, err
	}
	rows, err := generated.New().DeliveryCellStatesOfEnvironment(ctx, db.Generated(o.DB), generated.DeliveryCellStatesOfEnvironmentParams{
		TenantID: tenantID, EnvironmentUid: envUID,
	})
	if err != nil {
		return nil, fmt.Errorf("delivery outbox: cell states of environment %s: %w", environmentUID, err)
	}
	out := make([]ports.DeliveryCellState, 0, len(rows))
	for _, r := range rows {
		cs := ports.DeliveryCellState{
			EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid), CellID: r.CellID, BoundUID: r.BoundUid,
			AckedEpoch: r.AckedEpoch, AckedRevision: r.AckedRevision, AcceptedSeq: r.AcceptedSeq,
		}
		if r.StatusUid != nil {
			cs.Status = &ports.DeliveryStatus{
				CellID: r.CellID, EnvironmentUID: cs.EnvironmentUID, ResourceUID: *r.StatusUid,
				Seq: r.AcceptedSeq, PlacementEpoch: deref(r.StatusEpoch), Revision: deref(r.StatusRevision),
				Generation: deref(r.StatusGeneration), ObservedGeneration: deref(r.StatusObservedGeneration),
				Ready: r.StatusReady, SnapshotDigest: derefString(r.StatusDigest),
			}
		}
		out = append(out, cs)
	}
	return out, nil
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
