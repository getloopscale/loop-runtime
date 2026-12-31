// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/id"
)

// The rollback of an environment registered for delivery (§3 of the operator plan). It is a
// new revision of the environment, asked for through the outbox as a deploy is: the snapshot
// is the target release's render with the environment's configuration of now (#625), and
// the cell's agent takes it as it takes any revision, paused when the environment is (its last
// pause or resume that succeeded was a pause). No revision is ever written again.
//
// The target is a release that was ACTIVE and is SUPERSEDED. Asked for by ID, any other
// state is refused before anything is written: a SYNC_FAILED or CANCELLED release never ran
// and is never a target. Asked for as "the previous release", it is the release that was
// ACTIVE last before the one that is now: the release of the environment's succeeded
// operation of the highest revision that is SUPERSEDED.
//
// Nothing moves the releases here. The end of the rollback's operation does, in the
// transaction that ends it (migration 000123): a success makes the target ACTIVE and the
// release that was ACTIVE SUPERSEDED; any other end leaves both as they are. That end also
// closes the rollback's record, which this transaction opens.

// ReleaseRenderInputs gives the render input of a release in its environment now
// (scaling.ReleaseScaler).
type ReleaseRenderInputs interface {
	ReleaseRenderInput(ctx context.Context, release *db.Release) (manifests.RenderInput, error)
}

// OperatorRollbackReleases is what the rollback reads of the releases.
type OperatorRollbackReleases interface {
	GetActiveByEnvTx(ctx context.Context, tx db.DBTX, tenantID, projectID, env string) (*db.Release, error)
	GetByIDForTenant(ctx context.Context, tenantID, releaseID string) (*db.Release, error)
}

// OperatorRollbackDeps holds the dependencies of OperatorRollback.
type OperatorRollbackDeps struct {
	// Reader is the tenant scoped request pool the registration is read on.
	Reader db.DBTX
	Outbox DeliveryEnvironments
	// Pool runs the rollback in a READ COMMITTED transaction of its own that holds the
	// environment's lock, as the deploy does.
	Pool     *pgxpool.Pool
	Releases OperatorRollbackReleases
	Render   ReleaseRenderInputs
	// Log records the rollback on the rollback's transaction. Required: the end of the
	// operation closes the record, and the history of the project lists it.
	Log RollbackLog
}

// OperatorRollback rolls back the environments registered for delivery.
type OperatorRollback struct {
	deps OperatorRollbackDeps
}

// NewOperatorRollback returns the rollback of the environments registered for delivery.
func NewOperatorRollback(deps OperatorRollbackDeps) *OperatorRollback {
	return &OperatorRollback{deps: deps}
}

// OperatorRollbackAnswer is where a rollback stands once its operation was asked for.
type OperatorRollbackAnswer struct {
	RollbackID     string
	OperationID    string
	EnvironmentUID string
	// Current is the release ACTIVE when the rollback was asked for, Target the release it
	// brings back.
	Current, Target *db.Release
	Outcome         ports.DeliveryRequestOutcome
	State           ports.DeliveryOperationState
	// Revision is the operation's revision, 0 while it waits for its turn.
	Revision int64
}

// Registered reports whether the environment is registered for delivery: its rollback goes
// through the outbox, never through GitOps.
func (r *OperatorRollback) Registered(ctx context.Context, tenantID, projectID, environment string) (bool, error) {
	_, ok, err := r.deps.Outbox.LiveEnvironment(ctx, r.deps.Reader, tenantID, projectID, environment)
	if err != nil {
		return false, fmt.Errorf("rollback: read the delivery registration of %s/%s: %w", projectID, environment, err)
	}
	return ok, nil
}

// rollbackRequestDigest is the digest of what a rollback asks for: its kind, its target and
// the content of its snapshot.
func rollbackRequestDigest(targetID, snapshotDigest string) (string, error) {
	canonical, err := json.Marshal(struct {
		Kind           ports.DeliveryOperationKind `json:"kind"`
		ReleaseID      string                      `json:"releaseID"`
		SnapshotDigest string                      `json:"snapshotDigest"`
	}{ports.DeliveryOperationRollback, targetID, snapshotDigest})
	if err != nil {
		return "", fmt.Errorf("rollback request digest: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// errOperatorRollbackNotWired refuses a rollback of a registered environment when the
// composition root wired no render or no record of rollbacks.
var errOperatorRollbackNotWired = &loopruntimeerrors.LoopRuntimeError{
	Code:    loopruntimeerrors.ErrInternalError.Code,
	Message: "operator rollback: no release render or rollback log wired; set OperatorRollbackDeps.Render and Log at the composition root",
}

// Rollback asks for the rollback of a registered environment, in one transaction under the
// environment's lock: the target is resolved and rendered, the operation is asked for, and
// the record of the rollback is written, or none of it is.
func (r *OperatorRollback) Rollback(ctx context.Context, req RollbackRequest) (OperatorRollbackAnswer, error) {
	if r.deps.Render == nil || r.deps.Log == nil {
		return OperatorRollbackAnswer{}, errOperatorRollbackNotWired
	}
	// One operation per request, kept across the transaction's repetitions.
	operationID := uuid.NewString()
	rollbackID := id.GenerateRollbackID()
	answer, err := store.InDeliveryWorkerTransaction(ctx, r.deps.Pool, func(ptx pgx.Tx) (OperatorRollbackAnswer, error) {
		if err := lock.HoldEnvironmentLock(ctx, ptx, req.TenantID, req.ProjectID, req.Environment); err != nil {
			return OperatorRollbackAnswer{}, err
		}
		tx := &db.PgxTxAdapter{Tx: ptx}
		env, registered, err := r.deps.Outbox.LiveEnvironment(ctx, tx, req.TenantID, req.ProjectID, req.Environment)
		if err != nil {
			return OperatorRollbackAnswer{}, err
		}
		if !registered {
			return OperatorRollbackAnswer{}, fmt.Errorf("roll back %s/%s: no longer registered for delivery: %w",
				req.ProjectID, req.Environment, ports.ErrDeliveryEnvironmentNotFound)
		}
		current, err := r.deps.Releases.GetActiveByEnvTx(ctx, tx, req.TenantID, req.ProjectID, req.Environment)
		if err != nil {
			return OperatorRollbackAnswer{}, fmt.Errorf("rollback: get active release: %w", err)
		}
		if current == nil {
			return OperatorRollbackAnswer{}, loopruntimeerrors.ErrNoActiveRelease
		}
		target, err := r.target(ctx, tx, req, env)
		if err != nil {
			return OperatorRollbackAnswer{}, err
		}
		input, err := r.deps.Render.ReleaseRenderInput(ctx, target)
		if err != nil {
			return OperatorRollbackAnswer{}, fmt.Errorf("rollback: render release %s: %w", target.ID, err)
		}
		unpaused, err := manifests.RenderSnapshot(input)
		if err != nil {
			return OperatorRollbackAnswer{}, fmt.Errorf("rollback: render the snapshot of release %s: %w", target.ID, err)
		}
		snapshot, err := snapshotForPause(ctx, r.deps.Outbox, tx, req.TenantID, env, operationID, unpaused, renderedPaused(input))
		if err != nil {
			return OperatorRollbackAnswer{}, fmt.Errorf("rollback: %w", err)
		}
		digest, err := rollbackRequestDigest(target.ID, store.SnapshotDigest(snapshot))
		if err != nil {
			return OperatorRollbackAnswer{}, err
		}
		got, err := r.deps.Outbox.RequestOperation(ctx, tx, ports.DeliveryOperationRequest{
			DeliveryRevisionRequest: ports.DeliveryRevisionRequest{
				TenantID: req.TenantID, EnvironmentUID: env.UID, OperationID: operationID,
				OperationKind: ports.DeliveryOperationRollback, RequestDigest: digest, Snapshot: snapshot,
			},
			ReleaseID: target.ID, CorrelationID: req.CorrelationID,
		})
		if err != nil {
			return OperatorRollbackAnswer{}, err
		}
		if err := r.deps.Log.Start(ctx, tx, &db.Rollback{
			ID:       rollbackID,
			TenantID: req.TenantID, ProjectID: req.ProjectID, Environment: req.Environment,
			FromReleaseID: current.ID, FromBuildID: current.BuildID,
			ToReleaseID: target.ID, ToBuildID: target.BuildID,
			CreatedBy: req.UserID, CorrelationID: req.CorrelationID,
			OperationID: operationID,
		}); err != nil {
			return OperatorRollbackAnswer{}, fmt.Errorf("rollback: %w", err)
		}
		return OperatorRollbackAnswer{
			RollbackID: rollbackID, OperationID: operationID, EnvironmentUID: env.UID,
			Current: current, Target: target,
			Outcome: got.Outcome, State: got.State, Revision: got.Revision,
		}, nil
	})
	if err != nil {
		return OperatorRollbackAnswer{}, operatorRollbackRefusal(req, err)
	}
	return answer, nil
}

// target resolves the release the rollback brings back, and refuses one that was never
// ACTIVE or is ACTIVE now.
func (r *OperatorRollback) target(ctx context.Context, tx db.DBTX, req RollbackRequest, env ports.DeliveryEnvironment) (*db.Release, error) {
	targetID := req.ToReleaseID
	if targetID == "" {
		last, ok, err := r.deps.Outbox.LastActiveRelease(ctx, tx, req.TenantID, env.UID)
		if err != nil {
			return nil, fmt.Errorf("rollback: get the previous release: %w", err)
		}
		if !ok {
			return nil, loopruntimeerrors.ErrNoPreviousRelease
		}
		targetID = last
	}
	target, err := r.deps.Releases.GetByIDForTenant(ctx, req.TenantID, targetID)
	if err != nil {
		return nil, fmt.Errorf("rollback: get target release: %w", err)
	}
	// A release of another environment or project is not a target here, whatever state it
	// is in, and is answered as one that does not exist (#909).
	if target == nil || target.ProjectID != req.ProjectID || target.Environment != req.Environment ||
		!belongsToProject(target, req.ProjectRef) {
		return nil, loopruntimeerrors.ErrReleaseNotFound
	}
	if statemachine.State(target.Status) != statemachine.ReleaseSuperseded {
		return nil, &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrInvalidTransition.Code,
			Message: fmt.Sprintf("release %s is %s and cannot be rolled back to; only a release that was active, now %s, can be made active again",
				target.ID, target.Status, statemachine.ReleaseSuperseded),
		}
	}
	return target, nil
}

// operatorRollbackRefusal gives the outbox's refusals of a rollback the answer a client
// reads, as deployRefusal does for a deploy. The cause stays in the chain for errors.Is.
func operatorRollbackRefusal(req RollbackRequest, err error) error {
	var coded *loopruntimeerrors.LoopRuntimeError
	switch {
	case errors.Is(err, ports.ErrDeliveryEnvironmentRecovering):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrEnvironmentRecovering.Code,
			Message: fmt.Sprintf("%s/%s is recovering from a database restore; the rollback was not asked for, send it again in a moment",
				req.ProjectID, req.Environment),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentDeleting):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrProjectBeingDeleted.Code,
			Message: fmt.Sprintf("%s/%s is being deleted; the rollback was not asked for",
				req.ProjectID, req.Environment),
			Cause: err,
		}
	case errors.As(err, &coded):
		return err
	}
	return fmt.Errorf("roll back %s/%s: %w", req.ProjectID, req.Environment, err)
}
