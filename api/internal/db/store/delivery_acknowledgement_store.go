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

// Acknowledge records the agent's reply after it took a claimed command, wrote it when it
// is an apply, and read back the release and the record (migrations 000093 and 000099,
// delivery_acknowledge_command; formal/delivery/AckAttempt.tla Accept and
// StatusBinding.tla Ack). It runs only on the worker pool, as one statement the database
// commits, so what an outcome writes (a blocked command, a dropped claim) is durable before
// the agent hears of it:
//
//   - The claim must be the current, unexpired claim of a pending apply or rebind of the
//     cell, read with the row held (ErrDeliveryClaimNotCurrent; an expired claim is
//     dropped). The same reply sent again after a lost response is recognised by the claim
//     and the pair, generation and digest it recorded, and succeeds without changing
//     anything.
//   - A read-back digest other than the command's blocks the command
//     (ErrDeliveryDigestDiverged): nothing delivers it again.
//   - The acknowledgement binds the pair (resource UID, record UID) it read back. What that
//     replaces is retired for good, and so is whatever of a rebind's pair it did not find
//     live; a new record starts the accepted sequence again, and a new pair forgets the
//     status accepted from the old one. A retired resource or record is never bound again
//     (ErrDeliveryUIDRetired).
//
// The acknowledged key of the environment in the cell only grows, and every binding adds one
// to the binding generation.
func (o *PostgresDeliveryOutbox) Acknowledge(ctx context.Context, ack ports.DeliveryAck) error {
	id, claimID, err := parseClaim(ack.Claim)
	if err != nil {
		return err
	}
	switch {
	case ack.ResourceUID == "" || ack.RecordUID == "":
		return fmt.Errorf("delivery outbox: acknowledge: the resource or record UID is empty: %w", ports.ErrDeliveryInvalidRequest)
	case ack.Generation < 1:
		return fmt.Errorf("delivery outbox: acknowledge: generation %d is not a written resource's: %w", ack.Generation, ports.ErrDeliveryInvalidRequest)
	case !hexDigest.MatchString(ack.SnapshotDigest):
		return fmt.Errorf("delivery outbox: acknowledge: read-back digest %q is not a hex SHA-256: %w", ack.SnapshotDigest, ports.ErrDeliveryInvalidRequest)
	case len(ack.ResourceUID) > maxResourceUIDBytes || len(ack.RecordUID) > maxResourceUIDBytes:
		return fmt.Errorf("delivery outbox: acknowledge: a UID is above %d bytes: %w", maxResourceUIDBytes, ports.ErrDeliveryInvalidRequest)
	}
	if err := errors.Join(textTheDatabaseHolds("resource UID", ack.ResourceUID), textTheDatabaseHolds("record UID", ack.RecordUID)); err != nil {
		return err
	}
	pool, err := o.ownPool("acknowledge")
	if err != nil {
		return err
	}
	what := fmt.Sprintf("acknowledge command %s of cell %s under claim %s", ack.Claim.CommandID, ack.Claim.CellID, ack.Claim.ClaimID)
	outcome, err := generated.New().AcknowledgeDeliveryCommand(ctx, pool, generated.AcknowledgeDeliveryCommandParams{
		CellID: ack.Claim.CellID, ID: id, ClaimID: claimID, ResourceUid: ack.ResourceUID, RecordUid: ack.RecordUID,
		Generation: ack.Generation, SnapshotDigest: ack.SnapshotDigest,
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
	case "uid_retired":
		return fmt.Errorf("delivery outbox: %s: resource %s, record %s: %w", what, ack.ResourceUID, ack.RecordUID, ports.ErrDeliveryUIDRetired)
	}
	return fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}

// maxResourceUIDBytes bounds a resource UID (a Kubernetes UID is a 36-byte UUID), as
// migration 000095 does: a longer one could be bound and never retired, because the key
// of the retired UIDs holds it.
const maxResourceUIDBytes = 128

// ReportStatus judges one status of an environment's EnvironmentRelease in the agent's cell
// (migration 000099, delivery_report_status; StatusBinding.tla Receive and RequestRebind),
// only on the worker pool, as one statement the database commits. The pair (resource UID,
// record UID) is judged first: a status of a pair that is not bound returns
// ErrDeliveryPairNotBound, and the same statement issues a rebind of that pair when a pair
// is bound, neither UID is retired and no command of the environment in the cell is
// pending. A status of the bound pair is accepted with a sequence above the last one
// accepted, for the acknowledged epoch and a key whose apply command the cell acknowledged
// with the status's digest. A status whose acknowledgement can still come returns
// ErrDeliveryStatusAheadOfAck (the agent reports it again after the acknowledgement); any
// other returns ErrDeliveryStatusStale, and changes nothing.
func (o *PostgresDeliveryOutbox) ReportStatus(ctx context.Context, st ports.DeliveryStatus) error {
	envUID, err := parseDeliveryUUID("environment", st.EnvironmentUID)
	if err != nil {
		return err
	}
	switch {
	case st.CellID == "" || st.ResourceUID == "" || st.RecordUID == "":
		return fmt.Errorf("delivery outbox: report a status: the cell, the resource UID or the record UID is empty: %w", ports.ErrDeliveryInvalidRequest)
	case st.Seq < 1 || st.PlacementEpoch < 1 || st.Revision < 1:
		return fmt.Errorf("delivery outbox: report a status: sequence %d, epoch %d and revision %d must be positive: %w", st.Seq, st.PlacementEpoch, st.Revision, ports.ErrDeliveryInvalidRequest)
	case !hexDigest.MatchString(st.SnapshotDigest):
		return fmt.Errorf("delivery outbox: report a status: digest %q is not a hex SHA-256: %w", st.SnapshotDigest, ports.ErrDeliveryInvalidRequest)
	case len(st.ResourceUID) > maxResourceUIDBytes || len(st.RecordUID) > maxResourceUIDBytes:
		return fmt.Errorf("delivery outbox: report a status: a UID is above %d bytes: %w", maxResourceUIDBytes, ports.ErrDeliveryInvalidRequest)
	}
	if err := errors.Join(textTheDatabaseHolds("cell", st.CellID), textTheDatabaseHolds("resource UID", st.ResourceUID),
		textTheDatabaseHolds("record UID", st.RecordUID)); err != nil {
		return err
	}
	pool, err := o.ownPool("report a status")
	if err != nil {
		return err
	}
	what := fmt.Sprintf("status %d of resource %s and record %s for key (%d, %d) of environment %s in cell %s",
		st.Seq, st.ResourceUID, st.RecordUID, st.PlacementEpoch, st.Revision, st.EnvironmentUID, st.CellID)
	outcome, err := generated.New().ReportDeliveryStatus(ctx, pool, generated.ReportDeliveryStatusParams{
		CellID: st.CellID, EnvironmentUid: envUID, ResourceUid: st.ResourceUID, RecordUid: st.RecordUID, Seq: st.Seq,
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
	case "rebind_issued":
		return fmt.Errorf("delivery outbox: %s: a rebind of the pair is issued: %w", what, ports.ErrDeliveryPairNotBound)
	case "not_bound":
		return fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryPairNotBound)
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
			BoundRecordUID: r.BoundRecordUid, BindingGeneration: r.BindingGeneration,
			AckedEpoch: r.AckedEpoch, AckedRevision: r.AckedRevision, AcceptedSeq: r.AcceptedSeq,
		}
		if r.StatusUid != nil {
			cs.Status = &ports.DeliveryStatus{
				CellID: r.CellID, EnvironmentUID: cs.EnvironmentUID, ResourceUID: *r.StatusUid,
				RecordUID: derefString(r.StatusRecordUid),
				Seq:       r.AcceptedSeq, PlacementEpoch: deref(r.StatusEpoch), Revision: deref(r.StatusRevision),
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

// ConfirmRetirement records that the cell carried out a retire command (migration 000103,
// delivery_confirm_retirement; formal/delivery/DeliveryProtocol.tla ConfirmDeleted). It
// runs only on the worker pool, as one statement the database commits:
//
//   - The claim must be the current, unexpired claim of a pending retire command of the
//     cell (ErrDeliveryClaimNotCurrent; an expired claim is dropped). The same tomb sent
//     again under the same claim succeeds without changing anything.
//   - The tomb must reach the command's epoch (ErrDeliveryNotCleaned): a cell confirms only
//     a retirement its cleanup covers, and the command stays pending until it does.
//   - The confirmation of the last pending retirement of a deletion deletes the environment
//     and takes its deletion out of flight, in the same statement. It reports deleted as
//     true then.
func (o *PostgresDeliveryOutbox) ConfirmRetirement(ctx context.Context, in ports.DeliveryRetirement) (deleted bool, err error) {
	id, claimID, err := parseClaim(in.Claim)
	if err != nil {
		return false, err
	}
	if in.DeletedUpTo < 1 {
		return false, fmt.Errorf("delivery outbox: confirm retirement: tomb epoch %d is below 1: %w", in.DeletedUpTo, ports.ErrDeliveryInvalidRequest)
	}
	pool, err := o.ownPool("confirm retirement")
	if err != nil {
		return false, err
	}
	what := fmt.Sprintf("confirm retire command %s of cell %s under claim %s", in.Claim.CommandID, in.Claim.CellID, in.Claim.ClaimID)
	outcome, err := generated.New().ConfirmDeliveryRetirement(ctx, pool, generated.ConfirmDeliveryRetirementParams{
		CellID: in.Claim.CellID, ID: id, ClaimID: claimID, DeletedUpTo: in.DeletedUpTo,
	})
	if err != nil {
		return false, deliveryError(what, err)
	}
	switch outcome {
	case "confirmed", "replayed":
		return false, nil
	case "deleted":
		return true, nil
	case "not_current":
		return false, fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryClaimNotCurrent)
	case "not_retire":
		return false, fmt.Errorf("delivery outbox: %s: an apply or a rebind is confirmed by an acknowledgement: %w", what, ports.ErrDeliveryOperationNotSupported)
	case "not_cleaned":
		return false, fmt.Errorf("delivery outbox: %s: tomb at epoch %d: %w", what, in.DeletedUpTo, ports.ErrDeliveryNotCleaned)
	}
	return false, fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}
