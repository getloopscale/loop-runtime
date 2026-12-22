// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// Acknowledge records the agent's reply after it wrote a claimed command and read it back
// (migration 000093; formal/delivery/AckAttempt.tla Accept and StatusBinding.tla Bind and
// Rebind). It runs only on the worker pool, in one transaction of its own that locks the
// cell's command first and is committed before it returns:
//
//   - The claim must be the command's and unexpired on the database's clock, read with the
//     row held (ErrDeliveryClaimNotCurrent; the claim is dropped). The same reply sent again
//     after a lost response is recognised by the claim, UID and generation it recorded, and
//     succeeds without changing anything.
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
		return errors.New("delivery outbox: acknowledge: the resource UID is empty")
	case ack.Generation < 1:
		return fmt.Errorf("delivery outbox: acknowledge: generation %d is not a written resource's", ack.Generation)
	case !hexDigest.MatchString(ack.SnapshotDigest):
		return fmt.Errorf("delivery outbox: acknowledge: read-back digest %q is not a hex SHA-256", ack.SnapshotDigest)
	case ack.ReplacesUID == ack.ResourceUID:
		return errors.New("delivery outbox: acknowledge: a resource cannot replace itself")
	}
	what := "acknowledge command " + ack.Claim.CommandID
	return o.inTx(ctx, what, func(g generated.DBTX) error {
		q := generated.New()
		cmd, err := q.LockDeliveryCommandOfCell(ctx, g, generated.LockDeliveryCommandOfCellParams{ID: id, CellID: ack.Claim.CellID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("delivery outbox: %s of cell %s: %w", what, ack.Claim.CellID, ports.ErrDeliveryClaimNotCurrent)
			}
			return fmt.Errorf("delivery outbox: %s: lock it: %w", what, err)
		}
		if replay, err := ackReplay(cmd, claimID, ack); replay || err != nil {
			return err
		}
		current, err := q.DeliveryClaimIsCurrent(ctx, g, generated.DeliveryClaimIsCurrentParams{ClaimID: claimID, ID: id})
		if err != nil {
			return fmt.Errorf("delivery outbox: %s: read the claim: %w", what, err)
		}
		if !current {
			if err := q.DropDeliveryClaim(ctx, g, generated.DropDeliveryClaimParams{ID: id, ClaimID: claimID}); err != nil {
				return fmt.Errorf("delivery outbox: %s: drop the claim %s: %w", what, ack.Claim.ClaimID, err)
			}
			return fmt.Errorf("delivery outbox: %s under claim %s: %w", what, ack.Claim.ClaimID, ports.ErrDeliveryClaimNotCurrent)
		}
		if cmd.Kind != string(ports.DeliveryCommandApply) {
			return fmt.Errorf("delivery outbox: %s: a %s command is confirmed by its cleanup: %w", what, cmd.Kind, ports.ErrDeliveryOperationNotSupported)
		}
		if ack.SnapshotDigest != cmd.SnapshotDigest {
			if _, err := q.BlockDeliveryCommand(ctx, g, generated.BlockDeliveryCommandParams{
				LastError: fmt.Sprintf("the cell holds digest %s under revision %d, not %s", ack.SnapshotDigest, cmd.Revision, cmd.SnapshotDigest),
				ID:        id, ClaimID: claimID,
			}); err != nil {
				return fmt.Errorf("delivery outbox: %s: block it: %w", what, err)
			}
			return fmt.Errorf("delivery outbox: %s: read back %s, want %s: %w", what, ack.SnapshotDigest, cmd.SnapshotDigest, ports.ErrDeliveryDigestDiverged)
		}
		if err := bindResource(ctx, q, g, cmd, ack); err != nil {
			return fmt.Errorf("delivery outbox: %s: %w", what, err)
		}
		if err := q.AdvanceDeliveryAckedKey(ctx, g, generated.AdvanceDeliveryAckedKeyParams{
			AckedEpoch: cmd.PlacementEpoch, AckedRevision: cmd.Revision,
			EnvironmentUid: cmd.EnvironmentUid, CellID: cmd.CellID,
		}); err != nil {
			return fmt.Errorf("delivery outbox: %s: advance the acknowledged key: %w", what, err)
		}
		n, err := q.AcknowledgeDeliveryCommand(ctx, g, generated.AcknowledgeDeliveryCommandParams{
			ResourceUid: &ack.ResourceUID, Generation: &ack.Generation, ID: id, ClaimID: claimID,
		})
		if err != nil {
			return fmt.Errorf("delivery outbox: %s: %w", what, err)
		}
		if n != 1 {
			return fmt.Errorf("delivery outbox: %s: the locked command changed under the lock (%d rows)", what, n)
		}
		return nil
	}, ports.ErrDeliveryClaimNotCurrent, ports.ErrDeliveryDigestDiverged)
}

// ackReplay recognises the same reply sent again: the command already ended under this
// claim, acknowledged with the same UID and generation, or blocked by its digest.
func ackReplay(cmd generated.DeliveryCommand, claimID pgtype.UUID, ack ports.DeliveryAck) (bool, error) {
	if !cmd.ClaimID.Valid || cmd.ClaimID.Bytes != claimID.Bytes {
		return false, nil
	}
	switch ports.DeliveryCommandState(cmd.State) {
	case ports.DeliveryCommandAcknowledged:
		if cmd.AckedResourceUid != nil && *cmd.AckedResourceUid == ack.ResourceUID &&
			cmd.AckedGeneration != nil && *cmd.AckedGeneration == ack.Generation &&
			cmd.SnapshotDigest == ack.SnapshotDigest {
			return true, nil
		}
		return true, fmt.Errorf("delivery outbox: command %s was acknowledged under claim %s with another reply: %w",
			ack.Claim.CommandID, ack.Claim.ClaimID, ports.ErrDeliveryClaimNotCurrent)
	case ports.DeliveryCommandBlocked:
		return true, fmt.Errorf("delivery outbox: command %s is blocked: %w", ack.Claim.CommandID, ports.ErrDeliveryDigestDiverged)
	}
	return false, nil
}

// bindResource checks the acknowledged UID against the one bound for the environment in the
// cell, binding it on the first acknowledgement and rebinding it when the agent shows the
// bound one gone.
func bindResource(ctx context.Context, q *generated.Queries, g generated.DBTX, cmd generated.DeliveryCommand, ack ports.DeliveryAck) error {
	// The command's row lock serializes every binding of the environment in the cell: only
	// one command of the pair is pending, and a superseded or failed one has no claim.
	state, err := q.DeliveryCellStateOfCell(ctx, g, generated.DeliveryCellStateOfCellParams{EnvironmentUid: cmd.EnvironmentUid, CellID: cmd.CellID})
	first := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !first {
		return fmt.Errorf("read the cell state: %w", err)
	}
	if !first && state.BoundUid == ack.ResourceUID {
		return nil
	}
	if !first && (ack.ReplacesUID == "" || ack.ReplacesUID != state.BoundUid) {
		return fmt.Errorf("UID %s, bound %s: %w", ack.ResourceUID, state.BoundUid, ports.ErrDeliveryUIDNotBound)
	}
	retired, err := q.DeliveryUIDRetired(ctx, g, generated.DeliveryUIDRetiredParams{
		EnvironmentUid: cmd.EnvironmentUid, CellID: cmd.CellID, ResourceUid: ack.ResourceUID,
	})
	if err != nil {
		return fmt.Errorf("read the retired UIDs: %w", err)
	}
	if retired {
		return fmt.Errorf("UID %s: %w", ack.ResourceUID, ports.ErrDeliveryUIDRetired)
	}
	if first {
		if err := q.BindDeliveryCellState(ctx, g, generated.BindDeliveryCellStateParams{
			EnvironmentUid: cmd.EnvironmentUid, CellID: cmd.CellID, TenantID: cmd.TenantID,
			BoundUid: ack.ResourceUID, AckedEpoch: cmd.PlacementEpoch, AckedRevision: cmd.Revision,
		}); err != nil {
			return fmt.Errorf("bind UID %s: %w", ack.ResourceUID, err)
		}
		return nil
	}
	if err := q.RetireDeliveryUID(ctx, g, generated.RetireDeliveryUIDParams{
		EnvironmentUid: cmd.EnvironmentUid, CellID: cmd.CellID, TenantID: cmd.TenantID, ResourceUid: state.BoundUid,
	}); err != nil {
		return fmt.Errorf("retire UID %s: %w", state.BoundUid, err)
	}
	n, err := q.RebindDeliveryCellState(ctx, g, generated.RebindDeliveryCellStateParams{
		NewUid: ack.ResourceUID, EnvironmentUid: cmd.EnvironmentUid, CellID: cmd.CellID,
	})
	if err != nil {
		return fmt.Errorf("rebind UID %s in place of %s: %w", ack.ResourceUID, state.BoundUid, err)
	}
	if n != 1 {
		return fmt.Errorf("rebind UID %s: the locked cell state changed under the lock (%d rows)", ack.ResourceUID, n)
	}
	return nil
}

// ReportStatus accepts one status of an environment's EnvironmentRelease in the agent's
// cell, only on the worker pool, committed before it returns. It is accepted only from the bound UID, with a sequence above
// the last one accepted (ErrDeliveryStatusStale), for the acknowledged epoch and a key at
// or below the acknowledged one (ErrDeliveryStatusAheadOfAck; the agent reports it again
// after the acknowledgement). A status that is not accepted changes nothing.
func (o *PostgresDeliveryOutbox) ReportStatus(ctx context.Context, st ports.DeliveryStatus) error {
	envUID, err := parseDeliveryUUID("environment", st.EnvironmentUID)
	if err != nil {
		return err
	}
	switch {
	case st.CellID == "" || st.ResourceUID == "":
		return errors.New("delivery outbox: report a status: the cell or the resource UID is empty")
	case st.Seq < 1 || st.PlacementEpoch < 1 || st.Revision < 1:
		return fmt.Errorf("delivery outbox: report a status: sequence %d, epoch %d and revision %d must be positive", st.Seq, st.PlacementEpoch, st.Revision)
	case !hexDigest.MatchString(st.SnapshotDigest):
		return fmt.Errorf("delivery outbox: report a status: digest %q is not a hex SHA-256", st.SnapshotDigest)
	}
	pool, err := o.ownPool("report a status")
	if err != nil {
		return err
	}
	q := generated.New()
	n, err := q.AcceptDeliveryStatus(ctx, pool, generated.AcceptDeliveryStatusParams{
		Seq: st.Seq, ResourceUid: st.ResourceUID, Epoch: st.PlacementEpoch, Revision: st.Revision,
		Generation: st.Generation, ObservedGeneration: st.ObservedGeneration, Ready: st.Ready,
		SnapshotDigest: st.SnapshotDigest, EnvironmentUid: envUID, CellID: st.CellID,
	})
	if err != nil {
		return fmt.Errorf("delivery outbox: report status %d of environment %s: %w", st.Seq, st.EnvironmentUID, err)
	}
	if n == 1 {
		return nil
	}
	state, err := q.DeliveryCellStateOfCell(ctx, pool, generated.DeliveryCellStateOfCellParams{EnvironmentUid: envUID, CellID: st.CellID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("delivery outbox: status %d of environment %s before any acknowledgement in cell %s: %w", st.Seq, st.EnvironmentUID, st.CellID, ports.ErrDeliveryStatusAheadOfAck)
	case err != nil:
		return fmt.Errorf("delivery outbox: report status %d: read the cell state: %w", st.Seq, err)
	case state.BoundUid != st.ResourceUID || state.AcceptedSeq >= st.Seq || st.PlacementEpoch < state.AckedEpoch:
		return fmt.Errorf("delivery outbox: status %d of UID %s, bound %s, accepted up to %d: %w", st.Seq, st.ResourceUID, state.BoundUid, state.AcceptedSeq, ports.ErrDeliveryStatusStale)
	}
	return fmt.Errorf("delivery outbox: status %d for key (%d, %d), acknowledged (%d, %d): %w", st.Seq, st.PlacementEpoch, st.Revision, state.AckedEpoch, state.AckedRevision, ports.ErrDeliveryStatusAheadOfAck)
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
