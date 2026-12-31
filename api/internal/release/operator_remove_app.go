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
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The removal of an environment's last app (#1999; the plan's app removal row and section
// R4). The environment stays alive and serves nothing: Empty. The removal is a revision of
// the environment asked for through the outbox, rendered here at request time from the ACTIVE
// release without the app, which is the empty snapshot. The cell prepares it, reports it
// Ready with reason Empty, and the decision activates it: the release goes from ACTIVE to
// SUPERSEDED and the environment target keeps no ACTIVE release, in the decision's
// transaction (migration delivery_remove_app). A later deploy serves a release again.
//
// A removal waits for nothing: it is refused while any operation of the environment runs or
// waits, because a removal pending behind a deploy would undo that deploy once it started.
// Removing one app of several, a new release without the app, is not here yet.

// RemovalOutbox is what the removal reads and writes in the delivery outbox
// (store.PostgresDeliveryOutbox).
type RemovalOutbox interface {
	LiveEnvironment(ctx context.Context, q db.DBTX, tenantID, projectID, environment string) (ports.DeliveryEnvironment, bool, error)
	ConfigurationVersion(ctx context.Context, tx *db.PgxTxAdapter, tenantID, environmentUID string) (int64, error)
	RequestOperation(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error)
}

// RemovalReleases is what the removal reads of the releases.
type RemovalReleases interface {
	GetActiveByEnvTx(ctx context.Context, tx db.DBTX, tenantID, projectID, env string) (*db.Release, error)
}

// OperatorRemoveAppDeps holds the dependencies of OperatorRemoveApp.
type OperatorRemoveAppDeps struct {
	Outbox RemovalOutbox
	// Pool runs the removal in a READ COMMITTED transaction of its own that holds the
	// environment's lock, as the deploy does.
	Pool     *pgxpool.Pool
	Releases RemovalReleases
	// Render gives the apps the ACTIVE release runs in the environment.
	Render ReleaseRenderInputs
}

// OperatorRemoveApp removes the last app of the environments registered for delivery.
type OperatorRemoveApp struct {
	deps OperatorRemoveAppDeps
}

// NewOperatorRemoveApp returns the removal of the last app of environments registered for
// delivery.
func NewOperatorRemoveApp(deps OperatorRemoveAppDeps) *OperatorRemoveApp {
	return &OperatorRemoveApp{deps: deps}
}

// RemoveAppRequest names the app to remove and where.
type RemoveAppRequest struct {
	TenantID, ProjectID, Environment, App string
	CorrelationID                         string
}

// RemoveAppAnswer is where a removal stands once its operation was asked for.
type RemoveAppAnswer struct {
	OperationID    string
	EnvironmentUID string
	// ReleaseID is the ACTIVE release the removal was rendered from.
	ReleaseID string
	State     ports.DeliveryOperationState
	Revision  int64
}

// errOperatorRemoveAppNotWired refuses a removal when the composition root wired no render.
var errOperatorRemoveAppNotWired = &loopruntimeerrors.LoopRuntimeError{
	Code:    loopruntimeerrors.ErrInternalError.Code,
	Message: "operator remove app: no release render wired; set OperatorRemoveAppDeps.Render at the composition root",
}

// removalAsked is the operation a removal asked the outbox for, which its refusal names.
type removalAsked struct {
	operationID, environmentUID string
}

// removalRequestDigest is the digest of what a removal asks for: its kind, the release it was
// rendered from and the app it removes.
func removalRequestDigest(releaseID, app string) (string, error) {
	canonical, err := json.Marshal(struct {
		Kind      ports.DeliveryOperationKind `json:"kind"`
		ReleaseID string                      `json:"releaseID"`
		App       string                      `json:"app"`
	}{ports.DeliveryOperationRemoveApp, releaseID, app})
	if err != nil {
		return "", fmt.Errorf("removal request digest: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// RemoveApp asks for the removal of the environment's last app, in one transaction under the
// environment's lock: the ACTIVE release is read, the app is checked to be its only one, and
// the operation is asked for with the empty snapshot, or nothing is.
func (r *OperatorRemoveApp) RemoveApp(ctx context.Context, req RemoveAppRequest) (RemoveAppAnswer, error) {
	if r.deps.Render == nil {
		return RemoveAppAnswer{}, errOperatorRemoveAppNotWired
	}
	// One operation per request, kept across the transaction's repetitions.
	operationID := uuid.NewString()
	asked := removalAsked{operationID: operationID}
	answer, err := store.InDeliveryWorkerTransaction(ctx, r.deps.Pool, func(ptx pgx.Tx) (RemoveAppAnswer, error) {
		if err := lock.HoldEnvironmentLock(ctx, ptx, req.TenantID, req.ProjectID, req.Environment); err != nil {
			return RemoveAppAnswer{}, err
		}
		tx := &db.PgxTxAdapter{Tx: ptx}
		env, registered, err := r.deps.Outbox.LiveEnvironment(ctx, tx, req.TenantID, req.ProjectID, req.Environment)
		if err != nil {
			return RemoveAppAnswer{}, err
		}
		if !registered {
			return RemoveAppAnswer{}, loopruntimeerrors.ErrAppRemovalNotSupported
		}
		asked.environmentUID = env.UID
		active, err := r.deps.Releases.GetActiveByEnvTx(ctx, tx, req.TenantID, req.ProjectID, req.Environment)
		if err != nil {
			return RemoveAppAnswer{}, fmt.Errorf("remove app: get the active release: %w", err)
		}
		if active == nil {
			return RemoveAppAnswer{}, loopruntimeerrors.ErrNoActiveRelease
		}
		if err := r.checkLastApp(ctx, req, active); err != nil {
			return RemoveAppAnswer{}, err
		}
		version, err := r.deps.Outbox.ConfigurationVersion(ctx, tx, req.TenantID, env.UID)
		if err != nil {
			return RemoveAppAnswer{}, err
		}
		digest, err := removalRequestDigest(active.ID, req.App)
		if err != nil {
			return RemoveAppAnswer{}, err
		}
		got, err := r.deps.Outbox.RequestOperation(ctx, tx, ports.DeliveryOperationRequest{
			DeliveryRevisionRequest: ports.DeliveryRevisionRequest{
				TenantID: req.TenantID, EnvironmentUID: env.UID, OperationID: operationID,
				OperationKind: ports.DeliveryOperationRemoveApp, RequestDigest: digest,
				Snapshot: manifests.EmptySnapshot(),
			},
			ReleaseID: active.ID, CorrelationID: req.CorrelationID, ConfigurationVersion: version,
		})
		if err != nil {
			return RemoveAppAnswer{}, err
		}
		return RemoveAppAnswer{
			OperationID: operationID, EnvironmentUID: env.UID, ReleaseID: active.ID,
			State: got.State, Revision: got.Revision,
		}, nil
	})
	if err != nil {
		return RemoveAppAnswer{}, removalRefusal(req, asked, err)
	}
	return answer, nil
}

// checkLastApp refuses an app the ACTIVE release does not run, and one that is not its only
// app: removing one app of several is a new release without it, not an empty revision.
func (r *OperatorRemoveApp) checkLastApp(ctx context.Context, req RemoveAppRequest, active *db.Release) error {
	input, err := r.deps.Render.ReleaseRenderInput(ctx, active)
	if err != nil {
		return fmt.Errorf("remove app: read the apps of release %s: %w", active.ID, err)
	}
	found := false
	for _, app := range input.Apps {
		found = found || app.Name == req.App
	}
	switch {
	case !found:
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrAppNotFound.Code,
			Message: fmt.Sprintf("the active release %s of %s/%s runs no app %q",
				active.ID, req.ProjectID, req.Environment, req.App),
		}
	case len(input.Apps) > 1:
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrAppNotLast.Code,
			Message: fmt.Sprintf("%s/%s runs %d apps and only its last app can be removed for now; deploy without %q instead, nothing was changed",
				req.ProjectID, req.Environment, len(input.Apps), req.App),
		}
	}
	return nil
}

// removalRefusal gives the outbox's refusals of a removal the answer a client reads, as
// deployRefusal does for a deploy. The outbox names the operation that runs; the cause stays
// in the chain for errors.Is.
func removalRefusal(req RemoveAppRequest, refused removalAsked, err error) error {
	var coded *loopruntimeerrors.LoopRuntimeError
	switch {
	case errors.Is(err, ports.ErrDeliveryOperationInFlight):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrOperationInProgress.Code,
			Message: fmt.Sprintf("the app %q of %s/%s was not removed: %s",
				req.App, req.ProjectID, req.Environment,
				outboxReason(err, refused.operationID, refused.environmentUID, ports.ErrDeliveryOperationInFlight)),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryRemovalStale):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrRemovalStale.Code,
			Message: fmt.Sprintf("%s/%s changed while the removal of %q was prepared; nothing was changed, send the request again",
				req.ProjectID, req.Environment, req.App),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentDeleting):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrProjectBeingDeleted.Code,
			Message: fmt.Sprintf("%s/%s is being deleted; the app %q was not removed",
				req.ProjectID, req.Environment, req.App),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentRecovering):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrEnvironmentRecovering.Code,
			Message: fmt.Sprintf("%s/%s is recovering from a database restore; the removal was not asked for, send it again in a moment",
				req.ProjectID, req.Environment),
			Cause: err,
		}
	case errors.As(err, &coded):
		return err
	}
	return fmt.Errorf("remove app %q of %s/%s: %w", req.App, req.ProjectID, req.Environment, err)
}

// outboxReason is the refusal the outbox's function raised, as the database worded it: for a
// removal refused while another operation runs, it names that operation and says what to do.
// The outbox's error reads "delivery outbox: request <kind> <operation> of environment <uid>:
// <the database's message>: <the outbox's error>" (store.deliveryError).
func outboxReason(err error, operationID, environmentUID string, domain error) string {
	msg := err.Error()
	prefix := fmt.Sprintf("delivery outbox: request %s %s of environment %s: ", ports.DeliveryOperationRemoveApp, operationID, environmentUID)
	if i := strings.Index(msg, prefix); i >= 0 {
		msg = msg[i+len(prefix):]
	}
	return strings.TrimSuffix(msg, ": "+domain.Error())
}
