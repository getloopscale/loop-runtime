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
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/id"
)

// The deploy of an environment registered for delivery (§3.1 and §4.3 of the operator
// plan, #1568). Such an environment has a live row in delivery_environments, written when
// the environment was created in a cell of the operator; that row is the only thing that
// picks the path. Its deploy records the build's release, READY, and asks the outbox for
// the deploy's operation with the snapshot of the build's render, in one transaction under
// the environment's lock: the operation starts at once, or waits for the one in flight.
// The cell's agent takes the revision from there, and the decision worker ends it.
//
// The transaction runs under READ COMMITTED and is repeated whole only on the refusals
// store.InDeliveryWorkerTransaction names (#1615); every other error fails the deploy.

// DeliveryEnvironments is what the deploy of an environment registered for delivery reads
// and writes in the delivery outbox (store.PostgresDeliveryOutbox).
type DeliveryEnvironments interface {
	LiveEnvironment(ctx context.Context, q db.DBTX, tenantID, projectID, environment string) (ports.DeliveryEnvironment, bool, error)
	RequestOperation(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error)
	ReleaseHasDeliveryOperation(ctx context.Context, tenantID, releaseID string) (bool, error)
	LastActiveRelease(ctx context.Context, q db.DBTX, tenantID, environmentUID string) (string, bool, error)
	PauseState(ctx context.Context, q db.DBTX, tenantID, environmentUID, operationID string) (ports.DeliveryPauseState, error)
}

// pausedSnapshot renders a snapshot paused or not. A deploy or a rollback renders it when it
// is asked for, so it renders the environment paused when its last pause or resume that
// succeeded was a pause: a deploy never resumes an environment in silence.
type pausedSnapshot func(paused bool) ([]byte, error)

// renderedPaused is the pausedSnapshot of a render input.
func renderedPaused(input manifests.RenderInput) pausedSnapshot {
	return func(paused bool) ([]byte, error) {
		input.Paused = paused
		return manifests.RenderSnapshot(input)
	}
}

// errSnapshotCannotPause refuses the deploy of a paused environment whose build result
// renders its snapshot from something other than a render input.
var errSnapshotCannotPause = errors.New("the build's result renders no render input, so it cannot render the environment paused")

// sourcePaused is the pausedSnapshot of a build result's snapshot source.
func sourcePaused(source deploycontracts.SnapshotSource) pausedSnapshot {
	return func(paused bool) ([]byte, error) {
		if !paused {
			return source.Snapshot()
		}
		of, ok := source.(manifests.SnapshotOf)
		if !ok {
			return nil, fmt.Errorf("%w (%T)", errSnapshotCannotPause, source)
		}
		return renderedPaused(of.Input)(true)
	}
}

// snapshotForPause is the snapshot of the operation operationID in the environment env as it
// is paused now, read in tx under the environment's lock: unpaused when the environment is
// not, and render(true) when it is.
func snapshotForPause(ctx context.Context, outbox DeliveryEnvironments, tx db.DBTX, tenantID string,
	env ports.DeliveryEnvironment, operationID string, unpaused []byte, render pausedSnapshot) ([]byte, error) {
	state, err := outbox.PauseState(ctx, tx, tenantID, env.UID, operationID)
	if err != nil {
		return nil, fmt.Errorf("read the pause of environment %s: %w", env.UID, err)
	}
	if !state.Effective {
		return unpaused, nil
	}
	return render(true)
}

// OperatorDeployDeps holds the dependencies of OperatorDeploy.
type OperatorDeployDeps struct {
	// Reader is the tenant scoped request pool the registration is read on.
	Reader db.DBTX
	Outbox DeliveryEnvironments
	// Pool runs each attempt in a READ COMMITTED transaction of its own
	// (store.InDeliveryWorkerTransaction) that holds the environment's lock
	// (lock.HoldEnvironmentLock), the lock the GitOps path records its releases under.
	Pool         *pgxpool.Pool
	Releases     db.ReleaseStore
	Attestations store.AppAttestationStore
}

// OperatorDeploy deploys a completed build to an environment registered for delivery.
type OperatorDeploy struct {
	deps OperatorDeployDeps
}

// NewOperatorDeploy returns the deploy of the environments registered for delivery.
func NewOperatorDeploy(deps OperatorDeployDeps) *OperatorDeploy {
	return &OperatorDeploy{deps: deps}
}

// DeployAnswer is where a deploy stands once its operation was asked for.
type DeployAnswer struct {
	EnvironmentUID string
	OperationID    string
	ReleaseID      string
	Outcome        ports.DeliveryRequestOutcome
	State          ports.DeliveryOperationState
	// Revision is the operation's revision, 0 while it waits for its turn.
	Revision int64
}

// DeployRequest asks for the deploy of a build whose release is recorded.
type DeployRequest struct {
	Build     deploycontracts.ActivationBuild
	ReleaseID string
	Render    manifests.RenderInput
}

// deployOperationNamespace names the operation IDs of deploys (UUID version 5).
var deployOperationNamespace = uuid.MustParse("6f1d7c0e-2b8a-5e4f-9c3d-1a2b3c4d5e6f")

// DeployOperationID is the operation ID of the deploy of a build: one deploy per build, so
// every attempt to deliver the build asks for the same operation.
func DeployOperationID(buildID string) string {
	return uuid.NewSHA1(deployOperationNamespace, []byte("deploy/"+buildID)).String()
}

// deployRequestDigest is the digest of what a deploy asks for: its kind, its build and the
// content of its snapshot. The release is compared by the outbox apart from the digest.
func deployRequestDigest(buildID, snapshotDigest string) (string, error) {
	canonical, err := json.Marshal(struct {
		Kind           ports.DeliveryOperationKind `json:"kind"`
		BuildID        string                      `json:"buildID"`
		SnapshotDigest string                      `json:"snapshotDigest"`
	}{ports.DeliveryOperationDeploy, buildID, snapshotDigest})
	if err != nil {
		return "", fmt.Errorf("deploy request digest: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// Registered reports whether the environment is registered for delivery.
func (d *OperatorDeploy) Registered(ctx context.Context, tenantID, projectID, environment string) (bool, error) {
	_, ok, err := d.deps.Outbox.LiveEnvironment(ctx, d.deps.Reader, tenantID, projectID, environment)
	if err != nil {
		return false, fmt.Errorf("deploy: read the delivery registration of %s/%s: %w", projectID, environment, err)
	}
	return ok, nil
}

// Deploy records the build's release and asks for its deploy, in one transaction: both
// commit or neither does. The release ID is drawn first and the operation asked for before
// the release is written, because the background pool's role runs a function of the outbox
// only as the first write of its transaction (LD007, migration 000098). A build activated
// again draws another release under the same operation, which the outbox refuses as a
// conflict (409): the release that was asked for first is never replaced in silence.
func (d *OperatorDeploy) Deploy(ctx context.Context, build deploycontracts.ActivationBuild, result deploycontracts.BuildCallbackRequest) (DeployAnswer, error) {
	if result.Snapshot == nil {
		return DeployAnswer{}, fmt.Errorf("deploy build %s: the build's result carries no render input to make the snapshot from", build.ID)
	}
	render := sourcePaused(result.Snapshot)
	releaseID := id.GenerateReleaseID()
	return d.request(ctx, build, render, releaseID, func(tx db.DBTX) error {
		_, err := recordRelease(ctx, tx, d.deps.Releases, d.deps.Attestations, releaseID, build, result)
		return err
	})
}

// Request asks for the deploy of a release already recorded. Asked again with the same
// build, release and render, it answers where the deploy stands and records nothing.
func (d *OperatorDeploy) Request(ctx context.Context, req DeployRequest) (DeployAnswer, error) {
	if req.ReleaseID == "" {
		return DeployAnswer{}, fmt.Errorf("deploy build %s: a request names its release", req.Build.ID)
	}
	return d.request(ctx, req.Build, renderedPaused(req.Render), req.ReleaseID, func(db.DBTX) error { return nil })
}

// request asks for the deploy of the build's render in a transaction under the environment's
// lock, paused when the environment is, then runs after in the same transaction. The request
// digest is the build's render before the pause, so the deploy asked again after a pause or
// a resume is the same request.
func (d *OperatorDeploy) request(ctx context.Context, build deploycontracts.ActivationBuild, render pausedSnapshot,
	releaseID string, after func(tx db.DBTX) error) (DeployAnswer, error) {
	unpaused, err := render(false)
	if err != nil {
		return DeployAnswer{}, fmt.Errorf("deploy build %s: render the snapshot: %w", build.ID, err)
	}
	digest, err := deployRequestDigest(build.ID, store.SnapshotDigest(unpaused))
	if err != nil {
		return DeployAnswer{}, err
	}
	operationID := DeployOperationID(build.ID)
	answer, err := store.InDeliveryWorkerTransaction(ctx, d.deps.Pool, func(ptx pgx.Tx) (DeployAnswer, error) {
		if err := lock.HoldEnvironmentLock(ctx, ptx, build.TenantID, build.ProjectID, build.Environment); err != nil {
			return DeployAnswer{}, err
		}
		tx := &db.PgxTxAdapter{Tx: ptx}
		env, registered, err := d.deps.Outbox.LiveEnvironment(ctx, tx, build.TenantID, build.ProjectID, build.Environment)
		if err != nil {
			return DeployAnswer{}, err
		}
		if !registered {
			return DeployAnswer{}, fmt.Errorf("deploy build %s: %s/%s is no longer registered for delivery: %w",
				build.ID, build.ProjectID, build.Environment, ports.ErrDeliveryEnvironmentNotFound)
		}
		snapshot, err := snapshotForPause(ctx, d.deps.Outbox, tx, build.TenantID, env, operationID, unpaused, render)
		if err != nil {
			return DeployAnswer{}, fmt.Errorf("deploy build %s: %w", build.ID, err)
		}
		got, err := d.deps.Outbox.RequestOperation(ctx, tx, ports.DeliveryOperationRequest{
			DeliveryRevisionRequest: ports.DeliveryRevisionRequest{
				TenantID: build.TenantID, EnvironmentUID: env.UID, OperationID: operationID,
				OperationKind: ports.DeliveryOperationDeploy, RequestDigest: digest, Snapshot: snapshot,
			},
			ReleaseID: releaseID, CorrelationID: build.CorrelationID,
		})
		if err != nil {
			return DeployAnswer{}, err
		}
		if err := after(tx); err != nil {
			return DeployAnswer{}, err
		}
		return DeployAnswer{
			EnvironmentUID: env.UID, OperationID: operationID, ReleaseID: releaseID,
			Outcome: got.Outcome, State: got.State, Revision: got.Revision,
		}, nil
	})
	if err != nil {
		return DeployAnswer{}, deployRefusal(build, err)
	}
	return answer, nil
}

// deployRefusal gives the outbox's refusals of a deploy the answer a client reads: a
// conflict is a 409, a recovering environment a 503 with Retry-After. The cause stays in
// the chain for errors.Is.
func deployRefusal(build deploycontracts.ActivationBuild, err error) error {
	switch {
	case errors.Is(err, ports.ErrDeliveryOperationConflict):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrDeliveryOperationConflict.Code,
			Message: fmt.Sprintf("the deploy of build %s already asked for another release of %s/%s",
				build.ID, build.ProjectID, build.Environment),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentRecovering):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrEnvironmentRecovering.Code,
			Message: fmt.Sprintf("%s/%s is recovering from a database restore; the deploy of build %s was not asked for, send it again in a moment",
				build.ProjectID, build.Environment, build.ID),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentDeleting):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrProjectBeingDeleted.Code,
			Message: fmt.Sprintf("%s/%s is being deleted; the deploy of build %s was not asked for",
				build.ProjectID, build.Environment, build.ID),
			Cause: err,
		}
	}
	return fmt.Errorf("deploy build %s to %s/%s: %w", build.ID, build.ProjectID, build.Environment, err)
}

// DeliveryRouter sends each deploy to the path of its environment: the outbox for an
// environment registered for delivery, GitOps for any other.
type DeliveryRouter struct {
	Operator *OperatorDeploy
	GitOps   deploycontracts.DeliveryActivator
}

// errGitOpsRollbackOfARegisteredEnvironment refuses a GitOps rollback of an environment registered for
// delivery. Its rollback is a revision of the outbox (OperatorRollback), which the rollback
// orchestrator asks for before it reaches the router: a call that gets here is never
// delivered through GitOps.
var errGitOpsRollbackOfARegisteredEnvironment = fmt.Errorf("a GitOps rollback of an environment registered for delivery: %w", ports.ErrDeliveryOperationNotSupported)

// ReleaseHasDeliveryOperation reports whether a delivery operation names the release: the
// release of a deploy the outbox path committed. The build orchestrator reads it to tell a
// conflict of a delivered build from a real one.
func (r *DeliveryRouter) ReleaseHasDeliveryOperation(ctx context.Context, tenantID, releaseID string) (bool, error) {
	return r.Operator.deps.Outbox.ReleaseHasDeliveryOperation(ctx, tenantID, releaseID)
}

// Activate delivers a completed build on the path of its environment.
func (r *DeliveryRouter) Activate(ctx context.Context, build deploycontracts.ActivationBuild, result deploycontracts.BuildCallbackRequest) error {
	registered, err := r.Operator.Registered(ctx, build.TenantID, build.ProjectID, build.Environment)
	if err != nil {
		return err
	}
	if !registered {
		return r.GitOps.Activate(ctx, build, result)
	}
	_, err = r.Operator.Deploy(ctx, build, result)
	return err
}

// rollbackPath refuses a rollback of an environment registered for delivery and returns
// nil for one the GitOps path rolls back.
func (r *DeliveryRouter) rollbackPath(ctx context.Context, req deploycontracts.RollbackDeliveryRequest) error {
	registered, err := r.Operator.Registered(ctx, req.TenantID, req.ProjectID, req.Environment)
	if err != nil {
		return err
	}
	if registered {
		return fmt.Errorf("roll back %s/%s: %w", req.ProjectID, req.Environment, errGitOpsRollbackOfARegisteredEnvironment)
	}
	return nil
}

// RefuseRollback refuses a rollback of an environment registered for delivery.
func (r *DeliveryRouter) RefuseRollback(ctx context.Context, tenantID, projectID, environment string) error {
	return r.rollbackPath(ctx, deploycontracts.RollbackDeliveryRequest{TenantID: tenantID, ProjectID: projectID, Environment: environment})
}

// Rollback re-delivers a previous release through GitOps.
func (r *DeliveryRouter) Rollback(ctx context.Context, req deploycontracts.RollbackDeliveryRequest) error {
	if err := r.rollbackPath(ctx, req); err != nil {
		return err
	}
	return r.GitOps.Rollback(ctx, req)
}

// AwaitRollback waits for a rollback through GitOps.
func (r *DeliveryRouter) AwaitRollback(ctx context.Context, req deploycontracts.RollbackDeliveryRequest) error {
	if err := r.rollbackPath(ctx, req); err != nil {
		return err
	}
	return r.GitOps.AwaitRollback(ctx, req)
}

// RollbackConverged reports whether a rollback through GitOps converged.
func (r *DeliveryRouter) RollbackConverged(ctx context.Context, req deploycontracts.RollbackDeliveryRequest) (bool, error) {
	if err := r.rollbackPath(ctx, req); err != nil {
		return false, err
	}
	return r.GitOps.RollbackConverged(ctx, req)
}

var _ deploycontracts.DeliveryActivator = (*DeliveryRouter)(nil)
