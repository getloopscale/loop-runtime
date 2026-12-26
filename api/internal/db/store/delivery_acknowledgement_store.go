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
	"github.com/jackc/pgx/v5/pgtype"
)

// Acknowledge records the agent's reply after it took a claimed apply, wrote it and read
// back the release (migrations 000093 and 000103, delivery_acknowledge_command;
// formal/delivery/AckAttempt.tla Accept and StatusVersion.tla Ack). It runs only on the
// worker pool, as one statement the database commits, so what an outcome writes (a blocked
// command, a dropped claim) is durable before the agent hears of it:
//
//   - The claim must be the current, unexpired claim of a pending apply of the cell, read
//     with the row held (ErrDeliveryClaimNotCurrent; an expired claim is dropped). The same
//     reply sent again after a lost response is recognised by the claim and the UID,
//     generation and digest it recorded, and succeeds without changing anything.
//   - A read-back digest other than the command's blocks the command
//     (ErrDeliveryDigestDiverged): nothing delivers it again.
//   - The acknowledgement records the key and the release UID it read back, moves the
//     status version and drops the status held. A UID it replaces is retired, and a retired
//     UID is never acknowledged again (ErrDeliveryUIDRetired).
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
	case len(ack.ResourceUID) > maxResourceUIDBytes:
		return fmt.Errorf("delivery outbox: acknowledge: the resource UID is above %d bytes: %w", maxResourceUIDBytes, ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("resource UID", ack.ResourceUID); err != nil {
		return err
	}
	pool, err := o.ownPool("acknowledge")
	if err != nil {
		return err
	}
	what := fmt.Sprintf("acknowledge command %s of cell %s under claim %s", ack.Claim.CommandID, ack.Claim.CellID, ack.Claim.ClaimID)
	outcome, err := generated.New().AcknowledgeDeliveryCommand(ctx, pool, generated.AcknowledgeDeliveryCommandParams{
		CellID: ack.Claim.CellID, ID: id, ClaimID: claimID, ResourceUid: ack.ResourceUID,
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
		return fmt.Errorf("delivery outbox: %s: resource %s: %w", what, ack.ResourceUID, ports.ErrDeliveryUIDRetired)
	}
	return fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}

// maxResourceUIDBytes bounds a resource UID (a Kubernetes UID is a 36-byte UUID), as
// migration 000095 does: a longer one could be acknowledged and never retired, because the
// key of the retired UIDs holds it.
const maxResourceUIDBytes = 128

// MaxStatusVersionsBatch bounds the environments one StatusVersions call names, as
// migration 000103 does.
const MaxStatusVersionsBatch = 1000

// StatusVersions returns the status version of each of the cell's environments, in the
// order given (migration 000103, delivery_status_versions; StatusVersion.tla GetVersion),
// on the worker pool: 0 for an environment the cell never acknowledged.
func (o *PostgresDeliveryOutbox) StatusVersions(ctx context.Context, cellID string, environmentUIDs []string) ([]int64, error) {
	if cellID == "" || len(environmentUIDs) > MaxStatusVersionsBatch {
		return nil, fmt.Errorf("delivery outbox: status versions: an empty cell, or %d environments above %d: %w",
			len(environmentUIDs), MaxStatusVersionsBatch, ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("cell", cellID); err != nil {
		return nil, err
	}
	uids := make([]pgtype.UUID, len(environmentUIDs))
	for i, s := range environmentUIDs {
		u, err := parseDeliveryUUID("environment", s)
		if err != nil {
			return nil, err
		}
		uids[i] = u
	}
	pool, err := o.ownPool("status versions")
	if err != nil {
		return nil, err
	}
	versions, err := generated.New().DeliveryStatusVersions(ctx, pool, generated.DeliveryStatusVersionsParams{
		CellID: cellID, EnvironmentUids: uids,
	})
	if err != nil {
		return nil, deliveryError(fmt.Sprintf("status versions of %d environments in cell %s", len(uids), cellID), err)
	}
	if len(versions) != len(uids) {
		return nil, fmt.Errorf("delivery outbox: status versions: %d versions for %d environments", len(versions), len(uids))
	}
	return versions, nil
}

// CandidateOutcomes returns, for each candidate the cell names and in its order, how the
// operation of that revision stands (delivery_candidate_outcomes; ApplyDesign.tla Requery),
// on the worker pool: none for a revision the API did not deliver to the cell or no
// operation recorded, superseded for one delivered under another epoch.
func (o *PostgresDeliveryOutbox) CandidateOutcomes(ctx context.Context, cellID string, candidates []ports.DeliveryCandidate) ([]ports.DeliveryCandidateOutcome, error) {
	if cellID == "" || len(candidates) > MaxStatusVersionsBatch {
		return nil, fmt.Errorf("delivery outbox: candidate outcomes: an empty cell, or %d candidates above %d: %w",
			len(candidates), MaxStatusVersionsBatch, ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("cell", cellID); err != nil {
		return nil, err
	}
	uids := make([]pgtype.UUID, len(candidates))
	epochs := make([]int64, len(candidates))
	revisions := make([]int64, len(candidates))
	for i, c := range candidates {
		u, err := parseDeliveryUUID("environment", c.EnvironmentUID)
		if err != nil {
			return nil, err
		}
		if c.PlacementEpoch < 0 || c.Revision < 0 {
			return nil, fmt.Errorf("delivery outbox: candidate outcomes: environment %s names epoch %d and revision %d: %w",
				c.EnvironmentUID, c.PlacementEpoch, c.Revision, ports.ErrDeliveryInvalidRequest)
		}
		uids[i], epochs[i], revisions[i] = u, c.PlacementEpoch, c.Revision
	}
	pool, err := o.ownPool("candidate outcomes")
	if err != nil {
		return nil, err
	}
	rows, err := generated.New().DeliveryCandidateOutcomes(ctx, pool, generated.DeliveryCandidateOutcomesParams{
		CellID: cellID, EnvironmentUids: uids, PlacementEpochs: epochs, Revisions: revisions,
	})
	if err != nil {
		return nil, deliveryError(fmt.Sprintf("candidate outcomes of %d environments in cell %s", len(uids), cellID), err)
	}
	if len(rows) != len(candidates) {
		return nil, fmt.Errorf("delivery outbox: candidate outcomes: %d outcomes for %d candidates", len(rows), len(candidates))
	}
	out := make([]ports.DeliveryCandidateOutcome, len(rows))
	for i, r := range rows {
		out[i] = ports.DeliveryCandidateOutcome{Outcome: r.Outcome, ActiveRevision: r.ActiveRevision}
	}
	return out, nil
}

// ReportStatus judges one status of an environment's EnvironmentRelease in the agent's cell
// (migration 000103, delivery_report_status; StatusVersion.tla Receive), only on the worker
// pool, as one statement the database commits. The status is taken only at the version the
// outbox holds, for the acknowledged key, with the digest the key's apply was
// acknowledged with: it is held, the version moves, and changed is true. The status held
// sent again changes nothing (changed is false). Any other returns ErrDeliveryStatusStale.
//
// The status names the report of the cell's observation session it belongs to (migration
// 000105): it counts toward the environment's progress deadline only in the session's
// latest report, once. A status with an UnavailableReason says the agent could not
// observe the environment; it changes nothing the status held (changed is false).
func (o *PostgresDeliveryOutbox) ReportStatus(ctx context.Context, st ports.DeliveryStatus) (changed bool, err error) {
	if st.UnavailableReason != "" {
		return false, o.reportUnobservable(ctx, st)
	}
	envUID, err := parseDeliveryUUID("environment", st.EnvironmentUID)
	if err != nil {
		return false, err
	}
	session, err := parseDeliveryUUID("observation session", st.SessionID)
	if err != nil {
		return false, err
	}
	components, err := componentsJSON(st.Components)
	if err != nil {
		return false, err
	}
	switch {
	case st.CellID == "" || st.ResourceUID == "":
		return false, fmt.Errorf("delivery outbox: report a status: the cell or the resource UID is empty: %w", ports.ErrDeliveryInvalidRequest)
	case st.ReportSeq < 1:
		return false, fmt.Errorf("delivery outbox: report a status: report %d is below 1: %w", st.ReportSeq, ports.ErrDeliveryInvalidRequest)
	case st.Version < 0 || st.PlacementEpoch < 1 || st.Revision < 1 || st.Generation < 1 || st.ObservedGeneration < 0:
		return false, fmt.Errorf("delivery outbox: report a status: version %d must not be negative, epoch %d, revision %d and generation %d must be positive, and observed generation %d not negative: %w",
			st.Version, st.PlacementEpoch, st.Revision, st.Generation, st.ObservedGeneration, ports.ErrDeliveryInvalidRequest)
	case !hexDigest.MatchString(st.SnapshotDigest):
		return false, fmt.Errorf("delivery outbox: report a status: digest %q is not a hex SHA-256: %w", st.SnapshotDigest, ports.ErrDeliveryInvalidRequest)
	case len(st.ResourceUID) > maxResourceUIDBytes:
		return false, fmt.Errorf("delivery outbox: report a status: the resource UID is above %d bytes: %w", maxResourceUIDBytes, ports.ErrDeliveryInvalidRequest)
	}
	if err := errors.Join(textTheDatabaseHolds("cell", st.CellID), textTheDatabaseHolds("resource UID", st.ResourceUID)); err != nil {
		return false, err
	}
	pool, err := o.ownPool("report a status")
	if err != nil {
		return false, err
	}
	what := fmt.Sprintf("status at version %d of resource %s for key (%d, %d) of environment %s in cell %s",
		st.Version, st.ResourceUID, st.PlacementEpoch, st.Revision, st.EnvironmentUID, st.CellID)
	outcome, err := generated.New().ReportDeliveryStatus(ctx, pool, generated.ReportDeliveryStatusParams{
		CellID: st.CellID, EnvironmentUid: envUID, Version: st.Version, ResourceUid: st.ResourceUID,
		Epoch: st.PlacementEpoch, Revision: st.Revision, Generation: st.Generation,
		ObservedGeneration: st.ObservedGeneration, Ready: st.Ready, SnapshotDigest: st.SnapshotDigest,
		SessionID: session, ReportSeq: st.ReportSeq, Components: components,
	})
	if err != nil {
		return false, deliveryError(what, err)
	}
	switch outcome {
	case "accepted":
		return true, nil
	case "unchanged":
		return false, nil
	case "stale":
		return false, fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryStatusStale)
	}
	return false, fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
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
			EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid), CellID: r.CellID, AckedResourceUID: r.AckedResourceUid,
			AckedEpoch: r.AckedEpoch, AckedRevision: r.AckedRevision, StatusVersion: r.StatusVersion,
		}
		if r.StatusUid != nil {
			cs.Status = &ports.DeliveryStatus{
				CellID: r.CellID, EnvironmentUID: cs.EnvironmentUID, Version: *r.StatusBaseVersion, ResourceUID: *r.StatusUid,
				PlacementEpoch: deref(r.StatusEpoch), Revision: deref(r.StatusRevision),
				Generation: deref(r.StatusGeneration), ObservedGeneration: deref(r.StatusObservedGeneration),
				Ready: r.StatusReady, SnapshotDigest: derefString(r.StatusDigest),
			}
			components, err := componentsOf(r.StatusComponents)
			if err != nil {
				return nil, fmt.Errorf("delivery outbox: cell state of environment %s in cell %s: %w", environmentUID, r.CellID, err)
			}
			cs.Status.Components = components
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
