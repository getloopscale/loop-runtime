// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// ErrDeployInFlight is returned when the environment has a deploy that is not
// verified yet, so its running release is not what the GitOps repository holds.
var ErrDeployInFlight = errors.New("scaling: a deploy of the environment is in flight")

// ScalerReleaseReader reads the releases of an environment.
type ScalerReleaseReader interface {
	GetActiveByEnv(ctx context.Context, tenantID, projectID, env string) (*db.Release, error)
	ListByEnv(ctx context.Context, tenantID, projectID, env string, limit int) ([]db.Release, error)
}

// ScalerBuildReader reads the build a release delivered.
type ScalerBuildReader interface {
	GetByID(ctx context.Context, buildID string) (*db.Build, error)
	GetBuildApps(ctx context.Context, buildID string) ([]db.BuildAppSpec, error)
}

// SyncTrigger starts a sync of an ArgoCD Application.
type SyncTrigger interface {
	TriggerSync(ctx context.Context, appName string) error
}

// ScaleSyncQueue holds the environments whose sync waits for a running ArgoCD
// operation; ScaleSyncLoop drains it.
type ScaleSyncQueue interface {
	Enqueue(ctx context.Context, tenantID, project, env string) error
}

// Delivery is what became of a stored scaling config.
type Delivery int

const (
	// DeliveryNone: nothing runs in the environment, so the next deploy reads
	// the config.
	DeliveryNone Delivery = iota
	// DeliveryApplied: the manifests were pushed and their sync started.
	DeliveryApplied
	// DeliveryQueued: the manifests were pushed while another operation of the
	// Application ran, and ScaleSyncLoop syncs them once it ends.
	DeliveryQueued
)

// Bounds of the wait for a running operation inside the request. The CLI gives
// up on a request after 30 seconds (loop-cli LOOPSCALE_API_TIMEOUT), so the wait
// ends well before and a longer operation leaves the sync to the queue.
const (
	defaultOperationWait = 15 * time.Second
	defaultRetryInterval = 3 * time.Second
)

// RenderSettings is the platform configuration every render of an
// environment's manifests uses.
type RenderSettings struct {
	RegistryURL           string
	BaseDomain            string
	ClusterIssuer         string
	CustomDomainTLSAtEdge bool // Config.CustomDomainTLSAtEdge (#991)
	PrometheusAddress     string
	ProgressiveDelivery   bool
	LeanResources         bool
	CanaryPausePercent    int
}

// ReleaseScaler delivers the stored scaling config of an environment to its
// running workloads.
type ReleaseScaler struct {
	Releases ScalerReleaseReader
	Builds   ScalerBuildReader
	Configs  ScalingConfigReader
	Domains  deploycontracts.CustomDomainQuerier // optional
	Locker   deploycontracts.EnvironmentLocker
	GitOps   deploycontracts.GitOpsPusher
	Sync     SyncTrigger
	Render   RenderSettings
	// Plans answers the tenant's plan, which picks its pods' PriorityClass and
	// canary steps (#682), and the plan's body cap on the routes (#678).
	// Required: a render without it fails.
	Plans manifests.TenantPlanSource

	// Capacity admits what the delivery adds to the tenant's cell before the
	// push (#1027): a scale the cell cannot reach is refused with a
	// *placement.CapacityError and nothing reaches GitOps. Nil delivers
	// unmeasured.
	Capacity CapacityAdmitter

	// Queue takes the sync a running ArgoCD operation holds back past
	// OperationWait. Nil fails the delivery instead.
	Queue ScaleSyncQueue
	// OperationWait bounds how long a request waits for a running operation,
	// trying the sync every RetryInterval. Zero means the defaults above.
	OperationWait time.Duration
	RetryInterval time.Duration
}

// CapacityAdmitter admits a change to an environment's pods on the tenant's
// cell. Implemented by *placement.RoundRobinEngine.
type CapacityAdmitter interface {
	AdmitDemand(ctx context.Context, req placement.AdmitRequest) error
}

// gitOpsPushTimeout bounds the push, which runs outside the environment lock.
const gitOpsPushTimeout = 60 * time.Second

// inFlightLookback is how many of the environment's newest releases are checked
// for a deploy or rollback that has not finished.
const inFlightLookback = 5

// Deliver makes the environment's running workloads match its stored scaling
// config, and reports whether there was a running release to deliver to.
//
// It uses the path a deploy uses to change a workload on a cell: the manifests
// of the running release are rendered again with the stored config, pushed to
// the tenant's GitOps repository and synced by ArgoCD. The render keeps the
// build, so the pod template is the deployed one and only the replica count
// (or the autoscaler) changes. ArgoCD ignores spec.replicas when it compares,
// because an autoscaler may own it, but a sync applies the manifests as they
// are, so the sync is what carries the new count.
//
// Without a running release there is nothing to change and the first deploy
// reads the config (ScalingResolver). While a deploy or rollback is in flight
// the repository already holds manifests the running release did not render:
// Deliver returns ErrDeployInFlight and pushes nothing.
//
// ArgoCD refuses a sync while another operation of the Application runs, as
// right after a custom domain change. Deliver then tries again until that
// operation ends, within OperationWait, and past it queues the sync and
// reports DeliveryQueued: the manifests are pushed, and ScaleSyncLoop syncs
// them once the operation ends (#686).
func (s *ReleaseScaler) Deliver(ctx context.Context, tenantID, project, env string) (Delivery, error) {
	return s.deliver(ctx, tenantID, project, env, false)
}

// DeliverSaved is Deliver for a caller that has just put other manifests in
// the GitOps repository, as a rollback does with the ones of an older release:
// they carry the replica count of their day, and this puts the saved config
// back. With no config saved for any app of the running release it pushes
// nothing and reports false, because those manifests already hold.
//
// A sync queued behind a running operation counts as delivered.
func (s *ReleaseScaler) DeliverSaved(ctx context.Context, tenantID, project, env string) (bool, error) {
	delivery, err := s.deliver(ctx, tenantID, project, env, true)
	return delivery != DeliveryNone, err
}

func (s *ReleaseScaler) deliver(ctx context.Context, tenantID, project, env string, onlyIfSaved bool) (Delivery, error) {
	var push *deploycontracts.GitOpsPushOpts
	err := s.Locker.WithLock(ctx, tenantID, project, env, func(db.DBTX) error {
		opts, saved, renderErr := s.renderRunningRelease(ctx, tenantID, project, env)
		if renderErr == nil && (saved || !onlyIfSaved) {
			push = opts
		}
		return renderErr
	})
	if err != nil {
		return DeliveryNone, err
	}
	if push == nil {
		return DeliveryNone, nil
	}

	// Outside the lock, as the deploy does: it is network I/O.
	pushCtx, cancel := context.WithTimeout(ctx, gitOpsPushTimeout)
	defer cancel()
	if _, err := s.GitOps.Push(pushCtx, *push); err != nil {
		return DeliveryNone, fmt.Errorf("scaling: push manifests of %s/%s: %w", project, env, err)
	}

	appName, err := naming.ArgoAppName(tenantID, project, env)
	if err != nil {
		return DeliveryNone, fmt.Errorf("scaling: argocd application name: %w", err)
	}
	// The Application has no automated sync: without this the push changes
	// nothing on the cell.
	return s.syncOrQueue(ctx, tenantID, project, env, appName)
}

// syncOrQueue starts the sync of appName, waiting within OperationWait for an
// operation of the Application that is already running, and queues the sync
// when that operation outlasts the wait.
func (s *ReleaseScaler) syncOrQueue(ctx context.Context, tenantID, project, env, appName string) (Delivery, error) {
	wait, interval := s.OperationWait, s.RetryInterval
	if wait <= 0 {
		wait = defaultOperationWait
	}
	if interval <= 0 {
		interval = defaultRetryInterval
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		err := s.Sync.TriggerSync(waitCtx, appName)
		switch {
		case err == nil:
			return DeliveryApplied, nil
		case ctx.Err() != nil:
			return DeliveryNone, fmt.Errorf("scaling: sync %s: %w", appName, ctx.Err())
		case waitCtx.Err() != nil:
			// The wait ran out during a try: whether ArgoCD took the sync is
			// unknown, and a second sync of the same revision changes nothing.
			return s.queue(ctx, tenantID, project, env, appName)
		case !errors.Is(err, loopruntimeerrors.ErrSyncOperationInProgress):
			return DeliveryNone, fmt.Errorf("scaling: sync %s: %w", appName, err)
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return DeliveryNone, fmt.Errorf("scaling: sync %s: %w", appName, ctx.Err())
			}
			return s.queue(ctx, tenantID, project, env, appName)
		case <-time.After(interval):
		}
	}
}

func (s *ReleaseScaler) queue(ctx context.Context, tenantID, project, env, appName string) (Delivery, error) {
	if s.Queue == nil {
		return DeliveryNone, fmt.Errorf("scaling: sync %s: %w", appName, loopruntimeerrors.ErrSyncOperationInProgress)
	}
	if err := s.Queue.Enqueue(ctx, tenantID, project, env); err != nil {
		return DeliveryNone, fmt.Errorf("scaling: queue the sync of %s: %w", appName, err)
	}
	return DeliveryQueued, nil
}

// renderRunningRelease renders the manifests of the environment's running
// release with the stored scaling config, and reports whether any of its apps
// has one. It returns nil when nothing runs.
func (s *ReleaseScaler) renderRunningRelease(ctx context.Context, tenantID, project, env string) (*deploycontracts.GitOpsPushOpts, bool, error) {
	release, err := s.Releases.GetActiveByEnv(ctx, tenantID, project, env)
	if err != nil {
		return nil, false, fmt.Errorf("scaling: read running release of %s/%s: %w", project, env, err)
	}
	if release == nil {
		return nil, false, nil
	}
	if err := s.refuseDeployInFlight(ctx, release); err != nil {
		return nil, false, err
	}

	input, anySaved, err := s.releaseRenderInput(ctx, release)
	if err != nil {
		return nil, false, err
	}
	rendered, err := manifests.Render(input)
	if err != nil {
		return nil, false, fmt.Errorf("scaling: render manifests of release %s: %w", release.ID, err)
	}
	if s.Capacity != nil {
		demand, err := manifests.Demand(input)
		if err != nil {
			return nil, false, fmt.Errorf("scaling: demand of release %s: %w", release.ID, err)
		}
		if err := s.Capacity.AdmitDemand(ctx, placement.AdmitRequest{
			TenantID: tenantID, ProjectID: project, Environment: env,
			Demand: placement.Demand(demand), Reason: placement.RefusalScale,
		}); err != nil {
			return nil, false, fmt.Errorf("scaling: admit %s/%s on the tenant's cell: %w", project, env, err)
		}
	}
	return &deploycontracts.GitOpsPushOpts{
		TenantID:      tenantID,
		ProjectID:     project,
		Environment:   env,
		Manifests:     rendered,
		BuildID:       release.BuildID,
		ReleaseID:     release.ID,
		CorrelationID: release.CorrelationID,
	}, anySaved, nil
}

// RenderRelease renders the manifests release runs with in its own environment:
// the apps of its build and the images it delivered, with the scaling saved and
// the custom domains active in that environment. The release does not have to be
// stored yet, so a promote renders the one it is about to create.
func (s *ReleaseScaler) RenderRelease(ctx context.Context, release *db.Release) (string, error) {
	input, _, err := s.releaseRenderInput(ctx, release)
	if err != nil {
		return "", err
	}
	rendered, err := manifests.Render(input)
	if err != nil {
		return "", fmt.Errorf("scaling: render manifests of release %s: %w", release.ID, err)
	}
	return rendered, nil
}

// ReleaseRenderInput is what release renders with in its own environment now: the apps of
// its build and the images it delivered, with the scaling saved and the custom domains active
// in that environment. A rollback through the outbox renders its target's snapshot from it
// (#625).
func (s *ReleaseScaler) ReleaseRenderInput(ctx context.Context, release *db.Release) (manifests.RenderInput, error) {
	input, _, err := s.releaseRenderInput(ctx, release)
	return input, err
}

// releaseRenderInput is what release renders with, and whether any app of the
// release has a saved scaling config.
func (s *ReleaseScaler) releaseRenderInput(ctx context.Context, release *db.Release) (manifests.RenderInput, bool, error) {
	return s.releaseRenderInputWith(ctx, release, s.Configs)
}

// releaseRenderInputWith is releaseRenderInput with the scaling configs read
// from configs.
func (s *ReleaseScaler) releaseRenderInputWith(ctx context.Context, release *db.Release, configs ScalingConfigReader) (manifests.RenderInput, bool, error) {
	tenantID, project, env := release.TenantID, release.ProjectID, release.Environment
	build, err := s.Builds.GetByID(ctx, release.BuildID)
	if err != nil {
		return manifests.RenderInput{}, false, fmt.Errorf("scaling: read build %s: %w", release.BuildID, err)
	}
	if build == nil {
		return manifests.RenderInput{}, false, fmt.Errorf("scaling: build %s of release %s not found", release.BuildID, release.ID)
	}
	apps, err := s.Builds.GetBuildApps(ctx, release.BuildID)
	if err != nil {
		return manifests.RenderInput{}, false, fmt.Errorf("scaling: read apps of build %s: %w", release.BuildID, err)
	}
	// Pushed, an empty list would take every app of the environment down.
	if len(apps) == 0 {
		return manifests.RenderInput{}, false, fmt.Errorf("scaling: build %s of release %s lists no apps", release.BuildID, release.ID)
	}
	stored, anySaved := StoredScaling{Configs: configs}, false
	for i := range apps {
		var saved bool
		if apps[i], saved, err = stored.ApplyToApp(ctx, tenantID, project, env, apps[i]); err != nil {
			return manifests.RenderInput{}, false, err
		}
		anySaved = anySaved || saved
	}
	digests, err := releaseImageDigests(release, apps)
	if err != nil {
		return manifests.RenderInput{}, false, err
	}
	for _, app := range apps {
		if digests[app.Name] == "" {
			return manifests.RenderInput{}, false, loopruntimeerrors.NewReleaseImageNotRecorded(release.ID, app.Name)
		}
	}

	manifestApps, err := deploycontracts.BuildManifestApps(ctx, deploycontracts.BuildManifestAppsInput{
		RegistryURL: s.Render.RegistryURL,
		ProjectRef:  naming.ProjectRef(build.ProjectRef),
		TenantID:    tenantID,
		ProjectID:   project,
		Environment: env,
		CommitSHA:   build.CommitSHA,
		Apps:        apps,
		AppDigests:  digests,
		DomainStore: s.Domains,
	})
	if err != nil {
		return manifests.RenderInput{}, false, fmt.Errorf("scaling: %w", err)
	}
	// The plan the deploy rendered with, from the same source: the pod template,
	// PriorityClass included, stays the deployed one and no pod restarts (#682).
	plan, err := manifests.ResolveTenantPlan(ctx, s.Plans, tenantID)
	if err != nil {
		return manifests.RenderInput{}, false, fmt.Errorf("scaling: %w", err)
	}
	return manifests.RenderInput{
		TenantID:              tenantID,
		ProjectID:             project,
		Environment:           env,
		BuildID:               release.BuildID,
		ReleaseID:             release.ID,
		BaseDomain:            s.Render.BaseDomain,
		ClusterIssuerName:     s.Render.ClusterIssuer,
		CustomDomainTLSAtEdge: s.Render.CustomDomainTLSAtEdge,
		Apps:                  manifestApps,
		PrometheusAddress:     s.Render.PrometheusAddress,
		ProgressiveDelivery:   s.Render.ProgressiveDelivery,
		LeanResources:         s.Render.LeanResources,
		CanaryPausePercent:    s.Render.CanaryPausePercent,
		Plan:                  plan.Name,
		AppRequestBodyLimit:   plan.AppRequestBodyLimit,
	}, anySaved, nil
}

// refuseDeployInFlight returns ErrDeployInFlight when a release other than the
// running one is being delivered or rolled back.
func (s *ReleaseScaler) refuseDeployInFlight(ctx context.Context, running *db.Release) error {
	latest, err := s.Releases.ListByEnv(ctx, running.TenantID, running.ProjectID, running.Environment, inFlightLookback)
	if err != nil {
		return fmt.Errorf("scaling: list releases of %s/%s: %w", running.ProjectID, running.Environment, err)
	}
	for _, r := range latest {
		if r.ID == running.ID {
			continue
		}
		switch statemachine.State(r.Status) {
		case statemachine.ReleaseReady, statemachine.ReleasePending, statemachine.ReleaseRollingBack:
			return fmt.Errorf("%w: release %s is %s", ErrDeployInFlight, r.ID, r.Status)
		}
	}
	return nil
}

// releaseImageDigests maps each app to the image digest the release delivered.
// The release records one per app; a release written before it did carries only
// the digest of its first app.
func releaseImageDigests(release *db.Release, apps []db.BuildAppSpec) (map[string]string, error) {
	digests := make(map[string]string, len(apps))
	if len(release.Apps) > 0 {
		var delivered []deploycontracts.AppRelease
		if err := json.Unmarshal(release.Apps, &delivered); err != nil {
			return nil, fmt.Errorf("scaling: parse apps of release %s: %w", release.ID, err)
		}
		for _, app := range delivered {
			if app.ImageDigestSHA256 != "" {
				digests[app.Name] = app.ImageDigestSHA256
			}
		}
	}
	if len(apps) > 0 && digests[apps[0].Name] == "" && release.ImageDigest != nil {
		digests[apps[0].Name] = *release.ImageDigest
	}
	return digests, nil
}
