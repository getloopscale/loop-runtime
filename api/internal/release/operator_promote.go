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
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/id"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// PromotionRenderInputs gives what a release renders with in the environment it names: the
// apps of its build and the images it delivered, with that environment's saved scaling,
// custom domains and plan (scaling.ReleaseScaler).
type PromotionRenderInputs interface {
	ReleaseRenderInput(ctx context.Context, release *db.Release) (manifests.RenderInput, error)
}

// PromotionHostAuthorizer adds the hosts the target's apps are routed at to the target's
// delivery record (environments.DeliveryRegistration), as a deploy through the build route does.
type PromotionHostAuthorizer interface {
	AuthorizeAppHosts(ctx context.Context, tenantID, project, envName string, apps []ports.DeployedApp) error
}

// PromotionReleaseWriter records the target's release.
type PromotionReleaseWriter interface {
	Create(ctx context.Context, tx db.DBTX, release *db.Release) error
}

// OperatorPromoteDeps holds the dependencies of OperatorPromote.
type OperatorPromoteDeps struct {
	// Reader is the tenant scoped request pool the registrations are read on.
	Reader db.DBTX
	Outbox DeliveryEnvironments
	// Pool runs each attempt in a READ COMMITTED transaction of its own that holds the
	// target's environment lock, as a deploy does.
	Pool     *pgxpool.Pool
	Releases PromotionReleaseWriter
	Renders  PromotionRenderInputs
	// Hosts is nil for installs without the tenant's delivery records.
	Hosts PromotionHostAuthorizer
}

// OperatorPromote promotes a release between two environments registered for delivery.
type OperatorPromote struct {
	deps OperatorPromoteDeps
}

// NewOperatorPromote returns the promote of the environments registered for delivery.
func NewOperatorPromote(deps OperatorPromoteDeps) *OperatorPromote {
	return &OperatorPromote{deps: deps}
}

// OperatorPromotion is the promote of the target's release and where its operation stands.
type OperatorPromotion struct {
	Release *db.Release
	Answer  DeployAnswer
}

// promoteOperationNamespace names the operation IDs of promotes (UUID version 5).
var promoteOperationNamespace = uuid.MustParse("3b8e6f2a-9c41-5d07-8e2f-6a1c4d9b7e30")

// PromoteOperationID is the operation ID of a promote: one per release it records in the
// target, so each promote is an operation of its own.
func PromoteOperationID(targetReleaseID string) string {
	return uuid.NewSHA1(promoteOperationNamespace, []byte("promote/"+targetReleaseID)).String()
}

// promoteRequestDigest is the digest of what a promote asks for: its kind, the environment
// and release it takes the images from, and the content of the target's snapshot.
func promoteRequestDigest(sourceUID, sourceReleaseID, snapshotDigest string) (string, error) {
	canonical, err := json.Marshal(struct {
		Kind            ports.DeliveryOperationKind `json:"kind"`
		SourceUID       string                      `json:"sourceEnvironmentUID"`
		SourceReleaseID string                      `json:"sourceReleaseID"`
		SnapshotDigest  string                      `json:"snapshotDigest"`
	}{ports.DeliveryOperationPromote, sourceUID, sourceReleaseID, snapshotDigest})
	if err != nil {
		return "", fmt.Errorf("promote request digest: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// ByOperator reports whether a promote from one environment to another goes through the
// delivery outbox: both are registered for delivery. Neither registered is the GitOps path.
// One registered and the other not is ErrPromoteAcrossDeliveryPaths, whichever way: a tenant
// is placed in one cell, so the placement or a registration is broken, and the promote is
// neither recorded as a deploy nor pushed through GitOps.
func (p *OperatorPromote) ByOperator(ctx context.Context, tenantID, projectID, fromEnv, toEnv string) (bool, error) {
	_, _, byOperator, err := p.environments(ctx, p.deps.Reader, tenantID, projectID, fromEnv, toEnv)
	return byOperator, err
}

// environments reads the registrations of the source and the target on q.
func (p *OperatorPromote) environments(ctx context.Context, q db.DBTX, tenantID, projectID, fromEnv, toEnv string) (source, target ports.DeliveryEnvironment, byOperator bool, err error) {
	source, fromRegistered, err := p.deps.Outbox.LiveEnvironment(ctx, q, tenantID, projectID, fromEnv)
	if err != nil {
		return source, target, false, fmt.Errorf("promote: read the delivery registration of %s/%s: %w", projectID, fromEnv, err)
	}
	target, toRegistered, err := p.deps.Outbox.LiveEnvironment(ctx, q, tenantID, projectID, toEnv)
	if err != nil {
		return source, target, false, fmt.Errorf("promote: read the delivery registration of %s/%s: %w", projectID, toEnv, err)
	}
	if fromRegistered != toRegistered {
		return source, target, false, acrossDeliveryPaths(projectID, fromEnv, toEnv, fromRegistered)
	}
	return source, target, fromRegistered, nil
}

// acrossDeliveryPaths is the refusal of a promote between an environment the cell operator
// delivers and one GitOps delivers.
func acrossDeliveryPaths(projectID, fromEnv, toEnv string, fromByOperator bool) error {
	path := func(byOperator bool) string {
		if byOperator {
			return "the cell operator"
		}
		return "GitOps"
	}
	return &loopruntimeerrors.LoopRuntimeError{
		Code: loopruntimeerrors.ErrPromoteAcrossDeliveryPaths.Code,
		Message: fmt.Sprintf("%s/%s is delivered by %s and %s/%s by %s, so nothing was promoted: the environments of a project share one cell",
			projectID, fromEnv, path(fromByOperator), projectID, toEnv, path(!fromByOperator)),
	}
}

// Promote records the target's release and asks for the promote's operation, in one
// transaction under the target's environment lock: both commit or neither does. The target's
// snapshot is rendered there, under the lock, from the target's own configuration (its saved
// scaling, its custom domains, its plan and its secrets' names), so a scale or a domain of the
// target cannot change between the render and the request. The source environment and its
// release are only read. The operation is asked for before the release is written, because
// the background pool's role runs a function of the outbox only as the first write of its
// transaction (LD007).
func (p *OperatorPromote) Promote(ctx context.Context, req PromotionRequest, source *db.Release) (OperatorPromotion, error) {
	if source == nil {
		return OperatorPromotion{}, fmt.Errorf("promote %s/%s to %s: no source release", req.ProjectID, req.FromEnv, req.ToEnv)
	}
	target := promotedRelease(req, source)
	// The hosts are a function of the build's apps and the target's name, which no change to
	// the target's configuration moves, so they are added before the transaction, as a deploy
	// adds them before its build. A promote refused below leaves them authorized, as a deploy
	// whose build fails does.
	if _, _, byOperator, err := p.environments(ctx, p.deps.Reader, req.TenantID, req.ProjectID, req.FromEnv, req.ToEnv); err != nil {
		return OperatorPromotion{}, err
	} else if !byOperator {
		return OperatorPromotion{}, fmt.Errorf("promote %s/%s to %s: %w", req.ProjectID, req.FromEnv, req.ToEnv, ports.ErrDeliveryEnvironmentNotFound)
	}
	if err := p.authorizeHosts(ctx, req, target); err != nil {
		return OperatorPromotion{}, err
	}
	operationID := PromoteOperationID(target.ID)
	answer, err := store.InDeliveryWorkerTransaction(ctx, p.deps.Pool, func(ptx pgx.Tx) (DeployAnswer, error) {
		if err := lock.HoldEnvironmentLock(ctx, ptx, req.TenantID, req.ProjectID, req.ToEnv); err != nil {
			return DeployAnswer{}, err
		}
		tx := &db.PgxTxAdapter{Tx: ptx}
		// Read again under the lock, for the UUIDs the operation names. Both environments
		// deregistered since the check above leave empty UUIDs, which the outbox refuses.
		sourceEnv, targetEnv, _, err := p.environments(ctx, tx, req.TenantID, req.ProjectID, req.FromEnv, req.ToEnv)
		if err != nil {
			return DeployAnswer{}, err
		}
		snapshot, manifestsText, err := p.render(ctx, target)
		if err != nil {
			return DeployAnswer{}, err
		}
		digest, err := promoteRequestDigest(sourceEnv.UID, source.ID, store.SnapshotDigest(snapshot))
		if err != nil {
			return DeployAnswer{}, err
		}
		got, err := p.deps.Outbox.RequestOperation(ctx, tx, ports.DeliveryOperationRequest{
			DeliveryRevisionRequest: ports.DeliveryRevisionRequest{
				TenantID: req.TenantID, EnvironmentUID: targetEnv.UID, OperationID: operationID,
				OperationKind: ports.DeliveryOperationPromote, RequestDigest: digest, Snapshot: snapshot,
			},
			ReleaseID: target.ID, SourceEnvironmentUID: sourceEnv.UID, CorrelationID: req.CorrelationID,
		})
		if err != nil {
			return DeployAnswer{}, err
		}
		// The release records what it is delivered with, as a deploy's does: the target's render.
		if target.Artifacts, err = json.Marshal(map[string]string{"manifests": manifestsText}); err != nil {
			return DeployAnswer{}, fmt.Errorf("promote: marshal the artifacts of %s: %w", req.ToEnv, err)
		}
		if err := p.deps.Releases.Create(ctx, tx, target); err != nil {
			return DeployAnswer{}, fmt.Errorf("promote: create release in %s: %w", req.ToEnv, err)
		}
		return DeployAnswer{
			EnvironmentUID: targetEnv.UID, OperationID: operationID, ReleaseID: target.ID,
			Outcome: got.Outcome, State: got.State, Revision: got.Revision,
		}, nil
	})
	if err != nil {
		return OperatorPromotion{}, promoteRefusal(req, err)
	}
	return OperatorPromotion{Release: target, Answer: answer}, nil
}

// promotedRelease is the release a promote records in the target: the source's build and
// images, in the target, READY until the promote's operation ends.
func promotedRelease(req PromotionRequest, source *db.Release) *db.Release {
	return &db.Release{
		ID:            id.GenerateReleaseID(),
		BuildID:       source.BuildID,
		TenantID:      req.TenantID,
		ProjectID:     req.ProjectID,
		Environment:   req.ToEnv,
		Status:        string(statemachine.ReleaseReady),
		CorrelationID: req.CorrelationID,
		CreatedBy:     req.UserID,
		Apps:          source.Apps,
		// What is recorded about the image follows the image, as on the GitOps path.
		ImageDigest:              source.ImageDigest,
		ImageSignature:           source.ImageSignature,
		ImageSignedAt:            source.ImageSignedAt,
		ImageAttestationRekorURL: source.ImageAttestationRekorURL,
	}
}

// render is the target's snapshot and manifests, from the target's render input.
func (p *OperatorPromote) render(ctx context.Context, target *db.Release) ([]byte, string, error) {
	if p.deps.Renders == nil {
		return nil, "", fmt.Errorf("promote to %s: no renderer for the target's configuration", target.Environment)
	}
	input, err := p.deps.Renders.ReleaseRenderInput(ctx, target)
	if err != nil {
		return nil, "", fmt.Errorf("promote: render input of %s: %w", target.Environment, err)
	}
	if input.Environment != target.Environment || input.ReleaseID != target.ID {
		return nil, "", fmt.Errorf("promote: the render input names %s and release %s, not the target %s and release %s",
			input.Environment, input.ReleaseID, target.Environment, target.ID)
	}
	snapshot, err := manifests.RenderSnapshot(input)
	if err != nil {
		return nil, "", fmt.Errorf("promote: render the snapshot of %s: %w", target.Environment, err)
	}
	text, err := manifests.Render(input)
	if err != nil {
		return nil, "", fmt.Errorf("promote: render the manifests of %s: %w", target.Environment, err)
	}
	return snapshot, text, nil
}

// authorizeHosts adds the hosts of the target's routed apps to its delivery record, from the
// apps the target renders.
func (p *OperatorPromote) authorizeHosts(ctx context.Context, req PromotionRequest, target *db.Release) error {
	if p.deps.Hosts == nil {
		return nil
	}
	if p.deps.Renders == nil {
		return fmt.Errorf("promote to %s: no renderer for the target's configuration", req.ToEnv)
	}
	input, err := p.deps.Renders.ReleaseRenderInput(ctx, target)
	if err != nil {
		return fmt.Errorf("promote: render input of %s: %w", req.ToEnv, err)
	}
	apps := make([]ports.DeployedApp, 0, len(input.Apps))
	for _, app := range input.Apps {
		apps = append(apps, ports.DeployedApp{Name: app.Name, Type: app.Type})
	}
	if err := p.deps.Hosts.AuthorizeAppHosts(ctx, req.TenantID, req.ProjectID, req.ToEnv, apps); err != nil {
		return fmt.Errorf("promote: authorize the hosts of %s: %w", req.ToEnv, err)
	}
	return nil
}

// promoteRefusal gives the outbox's refusals of a promote the answer a client reads, as a
// deploy's: a conflict is a 409, a recovering environment a 503 with Retry-After.
func promoteRefusal(req PromotionRequest, err error) error {
	switch {
	case errors.Is(err, ports.ErrDeliveryOperationConflict):
		return &loopruntimeerrors.LoopRuntimeError{
			Code:    loopruntimeerrors.ErrDeliveryOperationConflict.Code,
			Message: fmt.Sprintf("the promote of %s/%s to %s already asked for another change", req.ProjectID, req.FromEnv, req.ToEnv),
			Cause:   err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentRecovering):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrEnvironmentRecovering.Code,
			Message: fmt.Sprintf("%s/%s is recovering from a database restore; nothing was promoted, send the promote again in a moment",
				req.ProjectID, req.ToEnv),
			Cause: err,
		}
	}
	return fmt.Errorf("promote %s/%s to %s: %w", req.ProjectID, req.FromEnv, req.ToEnv, err)
}
