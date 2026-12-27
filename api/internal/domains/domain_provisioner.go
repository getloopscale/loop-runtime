// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// DomainProvisionerStore abstracts the domain persistence needed by the provisioner.
type DomainProvisionerStore interface {
	FindAndClaimVerified(ctx context.Context) ([]ports.CustomDomain, error)
	FindRemoving(ctx context.Context) ([]ports.CustomDomain, error)
	// FindStaleProvisioning returns the domains in provisioning for longer than maxAge.
	FindStaleProvisioning(ctx context.Context, maxAge time.Duration) ([]ports.CustomDomain, error)
	ListActiveByApp(ctx context.Context, tenantID, project, app, env string) ([]ports.CustomDomain, error)
	TransitionStatus(ctx context.Context, domain, expectedStatus, newStatus string) error
	UpdateCFZoneStatus(ctx context.Context, domain, cfZoneStatus string) error
	UpdateFailure(ctx context.Context, domain, status, reason string) error
	Delete(ctx context.Context, domain string) error

	// v2: CF Zone Management
	FindPendingNS(ctx context.Context) ([]ports.CustomDomain, error)
	FindNSActive(ctx context.Context) ([]ports.CustomDomain, error)
}

// CFZoneStatusChecker checks CF zone activation status.
type CFZoneStatusChecker interface {
	GetZoneStatus(ctx context.Context, zoneID string) (string, error)
	TriggerActivationCheck(ctx context.Context, zoneID string) error
	DeleteZone(ctx context.Context, zoneID string) error
}

// errAppNotDeployed: the running release does not have the app the domain
// points to.
var errAppNotDeployed = errors.New("the domain's app is not part of the running release")

// errReleaseInFlight: a deploy wrote, or is about to write, the manifest of a
// release that is not the active one yet. The provisioner renders the active
// release, so a push now would put the previous build back.
var errReleaseInFlight = errors.New("a release of the environment is being delivered")

// errPushFailed: the GitOps repository refused the push. The domain keeps its
// status and the next cycle pushes again.
var errPushFailed = errors.New("gitops push failed")

// LatestReleases lists the releases of an environment, newest first.
type LatestReleases interface {
	ListByEnv(ctx context.Context, tenantID, projectID, env string, limit int) ([]db.Release, error)
}

// DomainReleaseReader fetches the active release for an environment.
type DomainReleaseReader interface {
	GetActiveByEnv(ctx context.Context, tenantID, projectID, env string) (*db.Release, error)
}

// DomainBuildReader fetches build data for manifest rendering.
type DomainBuildReader interface {
	GetByID(ctx context.Context, buildID string) (*db.Build, error)
	GetBuildApps(ctx context.Context, buildID string) ([]db.BuildAppSpec, error)
}

// DomainProvisioner picks up verified domains and provisions them via manifest re-render + gitops push.
// Also handles domain removal (removing → gitops cleanup → row deletion).
// Scans every 30 seconds, and at once when Wake is called. Between scans a short step
// reads the syncs it is waiting for, so a domain waits for Argo CD, not for a scan (#1352).
// MEET-2026-04-05-033: Background service — verify endpoint is DNS-only, provisioning is async.
// MEET-2026-04-06-034: Full implementation with manifest rendering and gitops push.
type DomainProvisioner struct {
	store                 DomainProvisionerStore
	releaseStore          DomainReleaseReader
	buildStore            DomainBuildReader
	gitops                deploycontracts.GitOpsPusher
	locker                deploycontracts.EnvironmentLocker
	logger                *slog.Logger
	baseDomain            string
	registryURL           string
	clusterIssuer         string // B14 (MEET-2026-04-23-058): required for manifest rendering
	prometheusAddr        string // argo-rollouts-progressive-delivery-plan T1.2 (D6)
	progressive           bool   // Config.ProgressiveDelivery (D8)
	leanResources         bool   // Config.LeanResources (T-08)
	customDomainTLSAtEdge bool   // Config.CustomDomainTLSAtEdge (#991)
	interval              time.Duration
	syncPoll              time.Duration       // the short step's interval (followWaiting)
	wake                  chan struct{}       // a scan requested by Wake; one pending at most
	cfZone                CFZoneStatusChecker // nil = v1 only, non-nil = v2 CF Zone polling
	savedScaling          SavedScaling        // nil = render the build's scaling
	sync                  SyncTrigger         // nil = push only; nothing reaches the cell until the next sync
	latest                LatestReleases      // nil = a release being delivered is not looked for
	// deliveryChanges delivers the domains of environments registered for delivery; nil =
	// every domain goes through the GitOps repository.
	deliveryChanges ports.DeliveryDomainChanges
	plans           manifests.TenantPlanSource
	// syncLandTimeout bounds how long a domain waits for the sync a push started to land
	// (awaitSync); a test sets its own.
	syncLandTimeout time.Duration
	// waiting holds the syncs this provisioner started and has not seen land, by domain
	// and step. The loop reads each once a tick and goes on to the next domain.
	waitingMu sync.Mutex
	waiting   map[string]syncWait
}

// syncWait is a sync the provisioner started: when, until when it waits for it, and the
// domain and workloads it waits for, which the short step needs to finish without a scan.
type syncWait struct {
	since, deadline time.Time
	domain          ports.CustomDomain
	healthOf        []string
}

// The keys of the syncs a domain waits for, by step, followed by the domain's ID: a name
// removed and added again is another registration, with waits of its own.
const (
	provisionKeyPrefix = "provision/"
	removeKeyPrefix    = "remove/"
)

// SyncTrigger starts the Argo CD sync of an Application, and tells when a sync started
// since a time has applied. Starting a sync is not applying it: Argo CD may hold the
// operation in its queue for minutes.
type SyncTrigger interface {
	TriggerSync(ctx context.Context, appName string) error
	// SyncAppliedSince reports whether a sync operation that started at since or later
	// has succeeded; an error says one failed or the Application cannot be read.
	SyncAppliedSince(ctx context.Context, appName string, since time.Time) (bool, error)
	// GetAppStatus reports whether the Application is synced and the Deployments of
	// deployedApps healthy.
	GetAppStatus(ctx context.Context, appName string, deployedApps []string) (synced bool, healthy bool, err error)
}

// defaultSyncLandTimeout is how long a domain waits for its sync to land before the
// provisioner pushes and syncs again.
const defaultSyncLandTimeout = 5 * time.Minute

// defaultSyncPollInterval is how often the short step reads the syncs the provisioner
// waits for. Argo CD applies a domain's sync in seconds when its queue is empty; the scan's
// 30 seconds added up to a minute to every add and removal (#1352). Each read is one call
// per waiting domain, and none when nothing waits.
const defaultSyncPollInterval = 2 * time.Second

// WithSync makes the provisioner sync the environment after each push. The
// Application of an environment has no automated sync, so a push alone leaves
// the cell as it was: the host a domain adds gets no route and no certificate,
// and the one it removes keeps both.
func (p *DomainProvisioner) WithSync(s SyncTrigger) *DomainProvisioner {
	p.sync = s
	return p
}

// WithDeliveryDomainChanges delivers the domains of the environments registered for
// delivery by domain changes, never through the GitOps repository: a domain is active once
// the change that carries it succeeded, and a removed one is deleted once the change without
// it succeeded. An environment that is not registered keeps the GitOps path.
func (p *DomainProvisioner) WithDeliveryDomainChanges(c ports.DeliveryDomainChanges) *DomainProvisioner {
	p.deliveryChanges = c
	return p
}

// deliveredChange asks for the domain change step makes of d and acts on where it stands.
// False when d's environment is not registered for delivery: the caller takes the GitOps
// path. Every other outcome is handled here, and a change still on its way leaves the domain
// as it is for a later pass.
func (p *DomainProvisioner) deliveredChange(ctx context.Context, d ports.CustomDomain, step ports.DomainChangeStep, log *slog.Logger, start time.Time) bool {
	if p.deliveryChanges == nil {
		return false
	}
	answer, err := p.deliveryChanges.Request(ctx, d, step)
	switch {
	case errors.Is(err, ports.ErrDeliveryEnvironmentNotFound):
		return false
	case errors.Is(err, ports.ErrDeliveryDomainAppNotInRelease) && step == ports.DomainChangeAdd:
		p.failProvisioning(ctx, d, appNotDeployedReason(d.AppName, d.Environment), log)
		return true
	case errors.Is(err, ports.ErrDeliveryNoReleaseToRender) && step == ports.DomainChangeRemove:
		// Nothing serves the environment, so no revision carries the host.
		log.Info("domain provisioner: no release to render on remove, deleting row directly")
		p.finishRemoval(ctx, d, log)
		return true
	case errors.Is(err, ports.ErrDeliveryNoReleaseToRender):
		log.Info("domain provisioner: no release to render the domain change with, waiting for a deploy")
		return true
	case err != nil:
		log.Warn("domain provisioner: the domain change was not asked for, asking again next tick", "step", step, "error", err)
		return true
	}
	log = log.With("operation_id", answer.OperationID, "state", answer.State, "asked", answer.Asked)
	switch {
	case answer.State == ports.DeliveryOperationState(ports.DeliveryTransitionSucceeded) && step == ports.DomainChangeAdd:
		p.activate(ctx, d, log, start)
	case answer.State == ports.DeliveryOperationState(ports.DeliveryTransitionSucceeded):
		p.finishRemoval(ctx, d, log)
	case answer.State == ports.DeliveryOperationState(ports.DeliveryTransitionFailed) && step == ports.DomainChangeAdd:
		p.failProvisioning(ctx, d, fmt.Sprintf("The domain change failed (%s): %s", answer.ReasonCode, answer.Reason), log)
	case answer.State == ports.DeliveryOperationState(ports.DeliveryTransitionFailed):
		// The host stays served: the domain stays in removing, and the next domain change of
		// the environment, which carries the list without it, removes it.
		log.Error("domain provisioner: the domain change that removes the domain failed", "reason_code", answer.ReasonCode, "reason", answer.Reason)
	default:
		log.Info("domain provisioner: the domain change is on its way")
	}
	return true
}

// failProvisioning moves the domain from provisioning to failed with reason.
func (p *DomainProvisioner) failProvisioning(ctx context.Context, d ports.CustomDomain, reason string, log *slog.Logger) {
	failed, err := nextDomainStatus(d.Domain, string(statemachine.DomainProvisioning), statemachine.DomainProvisionFail)
	if err != nil {
		log.Error("domain provisioner: no failed status for the domain", "error", err)
		return
	}
	if err := p.store.UpdateFailure(ctx, d.Domain, failed, reason); err != nil {
		log.Error("domain provisioner: failed to record failure", "error", err)
		return
	}
	leaveDomainList(ctx, p.deliveryChanges, d, log)
}

// leaveDomainList asks, for a domain that failed in an environment registered for delivery,
// the domain change without it, so the cell stops serving a route the change gave it. A
// change that cannot be asked for now is logged and not asked again: a deploy leaves out a
// domain the store no longer lists (formal/delivery/DomainRoutes.tla,
// DeployRendersOnlyListedDomains), and the next domain change of the environment leaves it
// out too, since a failed domain is never listed.
func leaveDomainList(ctx context.Context, changes ports.DeliveryDomainChanges, d ports.CustomDomain, log *slog.Logger) {
	if changes == nil {
		return
	}
	_, err := changes.Request(ctx, d, ports.DomainChangeRemove)
	switch {
	case err == nil, errors.Is(err, ports.ErrDeliveryEnvironmentNotFound), errors.Is(err, ports.ErrDeliveryNoReleaseToRender):
	default:
		log.Warn("domain: the domain change without a failed domain was not asked for", "domain", d.Domain, "error", err)
	}
}

// WithLatestReleases makes the provisioner wait while a release of the domain's
// environment is being delivered, which GetActiveByEnv cannot tell.
func (p *DomainProvisioner) WithLatestReleases(r LatestReleases) *DomainProvisioner {
	p.latest = r
	return p
}

// releaseInFlight reports whether the newest release of the domain's
// environment is between its creation and its activation. Call it under the
// environment lock: a deploy creates its release under the same lock.
func (p *DomainProvisioner) releaseInFlight(ctx context.Context, d ports.CustomDomain) (bool, error) {
	if p.latest == nil {
		return false, nil
	}
	newest, err := p.latest.ListByEnv(ctx, d.TenantID, d.ProjectName, d.Environment, 1)
	if err != nil {
		return false, fmt.Errorf("newest release lookup failed: %w", err)
	}
	if len(newest) == 0 {
		return false, nil
	}
	status := statemachine.State(newest[0].Status)
	return status == statemachine.ReleaseReady || status == statemachine.ReleasePending, nil
}

// pushUnderLock pushes the manifests a render under the environment lock
// produced, before that lock is released. A deploy creates its release under
// the same lock and pushes after it: pushed here, the provisioner's manifest
// cannot land after the deploy's and replace it.
func (p *DomainProvisioner) pushUnderLock(ctx context.Context, opts deploycontracts.GitOpsPushOpts) error {
	pushCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := p.gitops.Push(pushCtx, opts); err != nil {
		return fmt.Errorf("%w: %w", errPushFailed, err)
	}
	return nil
}

// startSync requests the sync of the domain's environment and records it under key, so
// later ticks can tell when it has landed (awaitSync). It does not wait: a domain went
// active while its sync sat in Argo CD's queue, and its host answered 404 for minutes
// (#962), and a wait inside the loop would hold every other domain behind it.
func (p *DomainProvisioner) startSync(ctx context.Context, key string, d ports.CustomDomain, healthOf []string) error {
	appName, err := naming.ArgoAppName(d.TenantID, d.ProjectName, d.Environment)
	if err != nil {
		return fmt.Errorf("argocd application name: %w", err)
	}
	since := time.Now()
	if err := p.sync.TriggerSync(ctx, appName); err != nil {
		return fmt.Errorf("sync %s: %w", appName, err)
	}
	timeout := p.syncLandTimeout
	if timeout <= 0 {
		timeout = defaultSyncLandTimeout
	}
	p.waitingMu.Lock()
	defer p.waitingMu.Unlock()
	if p.waiting == nil {
		p.waiting = map[string]syncWait{}
	}
	p.waiting[key] = syncWait{since: since, deadline: since.Add(timeout), domain: d, healthOf: healthOf}
	p.logger.Info("domain provisioner: sync requested", "key", key, "app", appName, "requested_at", since.UTC().Format(time.RFC3339Nano))
	return nil
}

// forget drops the sync recorded under key, if any.
func (p *DomainProvisioner) forget(key string) {
	p.waitingMu.Lock()
	delete(p.waiting, key)
	p.waitingMu.Unlock()
}

// awaitSync reads, once, whether the sync recorded under key has landed: an operation
// started since the request succeeded, the Application is synced, and, when
// healthOf names workloads (manifests.WorkloadName), they are healthy. waiting is false
// when no sync is recorded. A sync that failed, or did not land by its deadline, is forgotten and returned
// as an error, so the next tick pushes and syncs again. A read that fails is not taken for
// landed: the domain keeps waiting until its deadline.
func (p *DomainProvisioner) awaitSync(ctx context.Context, key string, d ports.CustomDomain, healthOf []string) (waiting, landed bool, err error) {
	p.waitingMu.Lock()
	w, ok := p.waiting[key]
	p.waitingMu.Unlock()
	if !ok {
		return false, false, nil
	}
	forget := func() { p.forget(key) }
	appName, err := naming.ArgoAppName(d.TenantID, d.ProjectName, d.Environment)
	if err != nil {
		forget()
		return true, false, fmt.Errorf("argocd application name: %w", err)
	}
	applied, err := p.sync.SyncAppliedSince(ctx, appName, w.since)
	if err != nil {
		forget()
		return true, false, fmt.Errorf("sync %s: %w", appName, err)
	}
	if applied {
		synced, healthy, statusErr := p.sync.GetAppStatus(ctx, appName, healthOf)
		switch {
		case statusErr != nil:
			p.logger.Warn("domain provisioner: the application's status cannot be read, still waiting",
				"app", appName, "error", statusErr)
		case synced && (healthy || len(healthOf) == 0):
			forget()
			// How long a domain waits on Argo CD, from the request to the tick that saw it
			// applied and healthy: the number #962 and #969 compare with the refresh interval.
			p.logger.Info("domain provisioner: sync landed", "key", key, "app", appName,
				"requested_at", w.since.UTC().Format(time.RFC3339Nano), "waited_seconds", time.Since(w.since).Seconds())
			return true, true, nil
		}
	}
	if time.Now().After(w.deadline) {
		forget()
		return true, false, fmt.Errorf("sync %s requested at %s has not landed by %s", appName, w.since.Format(time.RFC3339), w.deadline.Format(time.RFC3339))
	}
	return true, false, nil
}

// SavedScaling overlays the saved scaling configuration of an environment on
// the apps a build declared (scaling.StoredScaling).
type SavedScaling interface {
	Apply(ctx context.Context, tenantID, project, env string, apps []db.BuildAppSpec) ([]db.BuildAppSpec, error)
}

// WithSavedScaling makes every render carry the saved scaling configuration.
// The provisioner renders the running release again to add or remove a host;
// with the build's apps alone it would write the build's replica count to the
// GitOps repository and undo a scale made since the deploy.
func (p *DomainProvisioner) WithSavedScaling(s SavedScaling) *DomainProvisioner {
	p.savedScaling = s
	return p
}

// withSavedScaling returns apps with the saved scaling configuration applied.
func (p *DomainProvisioner) withSavedScaling(ctx context.Context, d ports.CustomDomain, apps []db.BuildAppSpec) ([]db.BuildAppSpec, error) {
	if p.savedScaling == nil {
		return apps, nil
	}
	scaled, err := p.savedScaling.Apply(ctx, d.TenantID, d.ProjectName, d.Environment, apps)
	if err != nil {
		return nil, fmt.Errorf("saved scaling lookup failed: %w", err)
	}
	return scaled, nil
}

// DomainProvisionerConfig holds configuration for the domain provisioner.
type DomainProvisionerConfig struct {
	Interval time.Duration
	// SyncPollInterval is the short step's interval: how often the syncs the provisioner
	// waits for are read between scans. Zero means defaultSyncPollInterval.
	SyncPollInterval      time.Duration
	BaseDomain            string
	RegistryURL           string
	ClusterIssuer         string // B14: ClusterIssuer for Certificate CRs
	CustomDomainTLSAtEdge bool   // Config.CustomDomainTLSAtEdge (#991)
	PrometheusAddress     string // argo-rollouts-progressive-delivery-plan T1.2 (D6)
	// ProgressiveDelivery and LeanResources are copied into every RenderInput
	// the provisioner builds (Config.ProgressiveDelivery / Config.LeanResources).
	ProgressiveDelivery bool
	LeanResources       bool
	// Plans answers the tenant's plan, which picks its pods' PriorityClass and
	// canary steps (#682), and the plan's body cap on the routes (#678).
	// Required: a render without it fails.
	Plans manifests.TenantPlanSource
}

// DefaultDomainProvisionerConfig returns sensible defaults.
func DefaultDomainProvisionerConfig() DomainProvisionerConfig {
	return DomainProvisionerConfig{
		Interval: 30 * time.Second,
	}
}

// NewDomainProvisioner creates a new DomainProvisioner.
func NewDomainProvisioner(
	store DomainProvisionerStore,
	releaseStore DomainReleaseReader,
	buildStore DomainBuildReader,
	gitops deploycontracts.GitOpsPusher,
	locker deploycontracts.EnvironmentLocker,
	logger *slog.Logger,
	cfg DomainProvisionerConfig,
) *DomainProvisioner {
	interval := cfg.Interval
	if interval == 0 {
		interval = 30 * time.Second
	}
	syncPoll := cfg.SyncPollInterval
	if syncPoll <= 0 {
		syncPoll = defaultSyncPollInterval
	}
	return &DomainProvisioner{
		store:                 store,
		releaseStore:          releaseStore,
		buildStore:            buildStore,
		gitops:                gitops,
		locker:                locker,
		logger:                logger,
		baseDomain:            cfg.BaseDomain,
		registryURL:           cfg.RegistryURL,
		clusterIssuer:         cfg.ClusterIssuer,     // B14
		prometheusAddr:        cfg.PrometheusAddress, // argo-rollouts-progressive-delivery-plan T1.2
		progressive:           cfg.ProgressiveDelivery,
		leanResources:         cfg.LeanResources,
		customDomainTLSAtEdge: cfg.CustomDomainTLSAtEdge,
		interval:              interval,
		syncPoll:              syncPoll,
		wake:                  make(chan struct{}, 1),
		plans:                 cfg.Plans,
	}
}

// WithCFZone enables CF Zone activation polling (v2).
func (p *DomainProvisioner) WithCFZone(cfZone CFZoneStatusChecker) *DomainProvisioner {
	p.cfZone = cfZone
	return p
}

// Wake asks for a scan now instead of at the next interval. The listener of the domain
// work channel calls it when a domain is marked verified or removing (DomainWorkChannel).
// It never blocks: a scan already pending covers any number of calls.
func (p *DomainProvisioner) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Start runs the provisioner loop until the context is cancelled. One goroutine runs the
// scans and the short step, so they never handle a domain at the same time.
func (p *DomainProvisioner) Start(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	poll := time.NewTicker(p.syncPoll)
	defer poll.Stop()

	p.logger.Info("domain provisioner started", "interval", p.interval, "sync_poll_interval", p.syncPoll)

	for {
		select {
		case <-ctx.Done():
			p.logger.Info("domain provisioner stopped")
			return
		case <-ticker.C:
			p.ProcessOnce(ctx)
		case <-p.wake:
			p.ProcessOnce(ctx)
		case <-poll.C:
			p.followWaiting(ctx)
		}
	}
}

// followWaiting is the short step: it reads, once each, the syncs the provisioner is waiting
// for, and finishes the domains whose sync landed, the same way a scan would. A sync that
// failed or passed its deadline is forgotten, and the next scan pushes and syncs again. A
// removal is finished only for a row the store still has in removing under the same ID:
// the scan finishes only the rows FindRemoving returns, and so does this step.
func (p *DomainProvisioner) followWaiting(ctx context.Context) {
	p.waitingMu.Lock()
	keys := make([]string, 0, len(p.waiting))
	for key := range p.waiting {
		keys = append(keys, key)
	}
	p.waitingMu.Unlock()
	slices.Sort(keys)

	var removed []syncWait
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		p.waitingMu.Lock()
		w, ok := p.waiting[key]
		p.waitingMu.Unlock()
		if !ok {
			continue
		}
		d := w.domain
		log := p.logger.With("domain", d.Domain, "tenant", d.TenantID, "project", d.ProjectName, "env", d.Environment)
		_, landed, err := p.awaitSync(ctx, key, d, w.healthOf)
		switch {
		case err != nil:
			log.Warn("domain provisioner: the sync did not land, pushing and syncing again next scan", "key", key, "error", err)
		case !landed:
		case strings.HasPrefix(key, provisionKeyPrefix):
			p.activate(ctx, d, log, time.Now())
		case strings.HasPrefix(key, removeKeyPrefix):
			removed = append(removed, w)
		}
	}
	if len(removed) == 0 {
		return
	}
	stillRemoving, err := p.store.FindRemoving(ctx)
	if err != nil {
		// The landed syncs are forgotten: the next scan pushes the same manifests again,
		// syncs, and finishes these removals then.
		p.logger.Error("domain provisioner: find removing failed, the next scan finishes the removals", "error", err)
		return
	}
	for _, w := range removed {
		d := w.domain
		log := p.logger.With("domain", d.Domain, "tenant", d.TenantID, "project", d.ProjectName, "env", d.Environment)
		if !slices.ContainsFunc(stillRemoving, func(r ports.CustomDomain) bool { return r.ID == d.ID }) {
			log.Info("domain provisioner: the domain is no longer being removed, its row stays")
			continue
		}
		p.finishRemoval(ctx, d, log)
	}
}

// ProcessOnce runs a single provisioning + removal cycle. Exported for testing (T-01 fix).
func (p *DomainProvisioner) ProcessOnce(ctx context.Context) {
	p.processVerified(ctx)
	p.processProvisioning(ctx)
	p.processPendingNS(ctx)
	p.processNSActive(ctx)
	p.processRemoving(ctx)
}

// --- v2: CF Zone activation polling ---

// processPendingNS checks CF zones waiting for nameserver propagation.
// For each domain in pending_ns: query CF API for zone status.
// If active → transition to ns_active. If > 48h → fail.
func (p *DomainProvisioner) processPendingNS(ctx context.Context) {
	if p.cfZone == nil {
		return // v1 mode — no CF zones to check
	}

	domains, err := p.store.FindPendingNS(ctx)
	if err != nil {
		p.logger.Error("domain provisioner: find pending_ns failed", "error", err)
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		if d.CFZoneID == nil || *d.CFZoneID == "" {
			continue
		}

		log := p.logger.With("domain", d.Domain, "zone_id", *d.CFZoneID)

		// Check timeout: 48h for NS propagation
		if time.Since(d.CreatedAt) > 48*time.Hour {
			log.Warn("domain provisioner: NS propagation timeout (48h)")
			failed, err := nextDomainStatus(d.Domain, d.Status, statemachine.DomainNSTimeout)
			if err != nil {
				log.Warn("domain provisioner: NS timeout skipped, status moved on", "error", err)
				continue
			}
			if err := p.store.UpdateFailure(ctx, d.Domain, failed, "Nameserver propagation timed out after 48 hours. Ensure nameservers are set correctly at your registrar."); err != nil {
				log.Error("domain provisioner: failed to record NS timeout", "error", err)
			}
			continue
		}

		// Query CF for zone status
		status, err := p.cfZone.GetZoneStatus(ctx, *d.CFZoneID)
		if err != nil {
			log.Warn("domain provisioner: CF zone status check failed", "error", err)
			continue
		}

		if status == "active" {
			log.Info("domain provisioner: CF zone active, transitioning to ns_active")
			if _, err := transitionDomain(ctx, p.store, d.Domain, string(statemachine.DomainPendingNS), statemachine.DomainNSActivated); err != nil {
				log.Error("domain provisioner: ns_active transition failed", "error", err)
				continue
			}
			if err := p.store.UpdateCFZoneStatus(ctx, d.Domain, "active"); err != nil {
				log.Error("domain provisioner: cf zone status update failed", "error", err)
			}
			metrics.CustomDomainsTotal.WithLabelValues(d.TenantID, "ns_active").Inc()
		} else {
			// Trigger activation check to speed up detection. Fire-and-forget by
			// design — no control flow depends on it and the next tick re-reads
			// the zone status regardless — but a failure is still reported,
			// matching the sibling CF status call above.
			if err := p.cfZone.TriggerActivationCheck(ctx, *d.CFZoneID); err != nil {
				log.Warn("domain provisioner: CF zone activation check trigger failed", "error", err)
			}
		}
	}
}

// processNSActive handles CF-managed domains where NS is active but not yet provisioned.
// Same logic as processVerified — claims ns_active→provisioning, renders manifests, pushes gitops.
func (p *DomainProvisioner) processNSActive(ctx context.Context) {
	if p.cfZone == nil {
		return
	}

	domains, err := p.store.FindNSActive(ctx)
	if err != nil {
		p.logger.Error("domain provisioner: find ns_active failed", "error", err)
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}

		// Check if there's an active release (same as v1 flow)
		preRelease, err := p.releaseStore.GetActiveByEnv(ctx, d.TenantID, d.ProjectName, d.Environment)
		if err != nil {
			p.logger.Error("domain provisioner: release lookup failed", "error", err, "domain", d.Domain)
			continue
		}
		if preRelease == nil {
			p.logger.Info("domain provisioner: no active release for ns_active domain, skipping (will provision on next deploy)",
				"domain", d.Domain, "tenant", d.TenantID, "project", d.ProjectName, "env", d.Environment)
			continue
		}

		// Transition ns_active → provisioning, then use the shared provisioning flow
		next, err := transitionDomain(ctx, p.store, d.Domain, string(statemachine.DomainNSActive), statemachine.DomainProvision)
		if err != nil {
			p.logger.Warn("domain provisioner: ns_active→provisioning failed", "domain", d.Domain, "error", err)
			continue
		}

		d.Status = next
		p.provisionDomain(ctx, d)
	}
}

// processVerified atomically claims verified→provisioning and provisions them.
func (p *DomainProvisioner) processVerified(ctx context.Context) {
	domains, err := p.store.FindAndClaimVerified(ctx)
	if err != nil {
		p.logger.Error("domain provisioner: claim verified failed", "error", err)
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		p.provisionDomain(ctx, d)
	}
}

// processProvisioning provisions again the domains a previous cycle left in
// provisioning: its push or its sync did not go through (Argo CD refuses a sync
// while another runs), or a deploy was in progress. Older than one interval, so
// a domain claimed in this cycle is not taken twice.
func (p *DomainProvisioner) processProvisioning(ctx context.Context) {
	domains, err := p.store.FindStaleProvisioning(ctx, p.interval)
	if err != nil {
		p.logger.Error("domain provisioner: find provisioning failed", "error", err)
		return
	}
	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		p.provisionDomain(ctx, d)
	}
}

// provisionDomain renders manifests with the custom domain and pushes to gitops.
// F-002 fix: Lock (fetch + render) → Unlock → Push → Update status.
// Pattern matches deploy flow in ContainerDeliveryActivator.
func (p *DomainProvisioner) provisionDomain(ctx context.Context, d ports.CustomDomain) {
	ctx, span := otel.Tracer("loop-runtime-api").Start(ctx, "loop-runtime.api.ports.provision",
		trace.WithAttributes(
			attribute.String("loop-runtime.tenant", d.TenantID),
			attribute.String("loop-runtime.domain", d.Domain),
		))
	defer span.End()

	log := p.logger.With("domain", d.Domain, "tenant", d.TenantID, "project", d.ProjectName, "app", d.AppName, "env", d.Environment)
	start := time.Now()

	// A sync started on an earlier tick: one read, then the next domain.
	key := provisionKeyPrefix + d.ID
	if waiting, landed, err := p.awaitSync(ctx, key, d, []string{manifests.WorkloadName(d.ProjectName, d.AppName)}); waiting {
		switch {
		case err != nil:
			log.Warn("domain provisioner: the sync did not land, pushing and syncing again next tick", "error", err)
			metrics.DomainProvisioningDuration.WithLabelValues("failure").Observe(time.Since(start).Seconds())
		case landed:
			p.activate(ctx, d, log, start)
		}
		return
	}

	if p.deliveredChange(ctx, d, ports.DomainChangeAdd, log, start) {
		return
	}

	// Pre-check: is there an active release? (quick read, no lock)
	preRelease, err := p.releaseStore.GetActiveByEnv(ctx, d.TenantID, d.ProjectName, d.Environment)
	if err != nil {
		log.Error("domain provisioner: release lookup failed", "error", err)
		return
	}
	if preRelease == nil {
		log.Info("domain provisioner: no active release, skipping (will be included on next deploy)")
		return
	}

	// Phase A: Lock → re-read release (HIGH-04: release may have been superseded) + render.
	var rendered string
	var pushOpts deploycontracts.GitOpsPushOpts

	lockErr := p.locker.WithLock(ctx, d.TenantID, d.ProjectName, d.Environment, func(tx db.DBTX) error {
		// HIGH-04 fix: re-read release inside lock to prevent using a superseded release
		if inFlight, err := p.releaseInFlight(ctx, d); err != nil {
			return fmt.Errorf("%w: %w", errReleaseInFlight, err)
		} else if inFlight {
			return errReleaseInFlight
		}
		release, err := p.releaseStore.GetActiveByEnv(ctx, d.TenantID, d.ProjectName, d.Environment)
		if err != nil || release == nil {
			return fmt.Errorf("no active release inside lock")
		}

		build, err := p.buildStore.GetByID(ctx, release.BuildID)
		if err != nil || build == nil {
			return fmt.Errorf("build lookup failed (build_id=%s): %w", release.BuildID, err)
		}

		apps, err := p.buildStore.GetBuildApps(ctx, release.BuildID)
		if err != nil {
			return fmt.Errorf("build apps lookup failed: %w", err)
		}
		// A release without the domain's app renders no route for the domain.
		// Marking it active then would leave the host answering 404.
		if !slices.ContainsFunc(apps, func(a db.BuildAppSpec) bool { return a.Name == d.AppName }) {
			return errAppNotDeployed
		}
		if apps, err = p.withSavedScaling(ctx, d, apps); err != nil {
			return err
		}

		// CHG-2026-04-29-DOGFOOD iter 8 — the manifest builder now requires a
		// per-app digest (the supply-chain VAP rejects tag refs). In the domain
		// provisioner the only available source is release.ImageDigest, which
		// phaseACreateRelease populates for Apps[0] only (per ADR-0014).
		// Multi-app custom domains are not emitted here — fail explicitly
		// instead of producing a manifest with the wrong image.
		appDigests := make(map[string]string, len(apps))
		if release.ImageDigest != nil && *release.ImageDigest != "" && len(apps) > 0 {
			appDigests[apps[0].Name] = *release.ImageDigest
		}

		// F-010: shared manifest building function
		manifestApps, err := deploycontracts.BuildManifestApps(ctx, deploycontracts.BuildManifestAppsInput{
			RegistryURL: p.registryURL,
			TenantID:    d.TenantID,
			ProjectID:   d.ProjectName,
			Environment: d.Environment,
			CommitSHA:   build.CommitSHA,
			Apps:        apps,
			AppDigests:  appDigests,
			DomainStore: p.store,
		})
		if err != nil {
			return err
		}

		// Plan v1.2 T3.1 — propagate Render error inside the lock so the
		// caller can fail the domain provisioning gracefully.
		// The plan the deploy rendered with, from the same source: the pods keep
		// their PriorityClass and do not restart for a domain (#682).
		plan, err := manifests.ResolveTenantPlan(ctx, p.plans, d.TenantID)
		if err != nil {
			return err
		}
		renderedYAML, renderErr := manifests.Render(manifests.RenderInput{
			TenantID:              d.TenantID,
			ProjectID:             d.ProjectName,
			Environment:           d.Environment,
			BuildID:               release.BuildID,
			ReleaseID:             release.ID,
			BaseDomain:            p.baseDomain,
			ClusterIssuerName:     p.clusterIssuer, // B14
			CustomDomainTLSAtEdge: p.customDomainTLSAtEdge,
			Apps:                  manifestApps,
			// argo-rollouts-progressive-delivery-plan T1.2.
			PrometheusAddress:   p.prometheusAddr,
			ProgressiveDelivery: p.progressive,
			LeanResources:       p.leanResources,
			Plan:                plan.Name,
			AppRequestBodyLimit: plan.AppRequestBodyLimit,
		})
		if renderErr != nil {
			return fmt.Errorf("manifests.Render: %w", renderErr)
		}
		rendered = renderedYAML

		pushOpts = deploycontracts.GitOpsPushOpts{
			TenantID:      d.TenantID,
			ProjectID:     d.ProjectName,
			Environment:   d.Environment,
			Manifests:     rendered,
			BuildID:       release.BuildID,
			ReleaseID:     release.ID,
			CorrelationID: d.ID,
		}

		return p.pushUnderLock(ctx, pushOpts)
	})

	if errors.Is(lockErr, errReleaseInFlight) {
		log.Info("domain provisioner: not pushing over a release in delivery, provisioning after it", "reason", lockErr)
		return // stay in provisioning: processProvisioning takes it again
	}
	if errors.Is(lockErr, errPushFailed) {
		// F-007 fix: on gitops error, stay in provisioning (retry next cycle or next deploy).
		log.Warn("domain provisioner: gitops push failed, will retry", "error", lockErr)
		metrics.DomainProvisioningDuration.WithLabelValues("failure").Observe(time.Since(start).Seconds())
		return
	}
	if lockErr != nil {
		log.Error("domain provisioner: lock/render failed", "error", lockErr)
		metrics.DomainProvisioningDuration.WithLabelValues("failure").Observe(time.Since(start).Seconds())
		failed, smErr := nextDomainStatus(d.Domain, string(statemachine.DomainProvisioning), statemachine.DomainProvisionFail)
		if smErr != nil {
			log.Error("domain provisioner: failure transition not in the domain machine", "error", smErr)
			return
		}
		reason := fmt.Sprintf("Provisioning failed: %v", lockErr)
		if errors.Is(lockErr, errAppNotDeployed) {
			reason = appNotDeployedReason(d.AppName, d.Environment)
		}
		if err2 := p.store.UpdateFailure(ctx, d.Domain, failed, reason); err2 != nil {
			log.Error("domain provisioner: failed to record failure", "error", err2)
		}
		return
	}

	// Phase B: sync. The host is in the GitOps repository and not on the cell yet: the
	// domain stays in provisioning until a later tick sees the sync land (awaitSync).
	if p.sync != nil {
		if err := p.startSync(ctx, key, d, []string{manifests.WorkloadName(d.ProjectName, d.AppName)}); err != nil {
			log.Warn("domain provisioner: sync after push failed, will retry", "error", err)
			metrics.DomainProvisioningDuration.WithLabelValues("failure").Observe(time.Since(start).Seconds())
		}
		return // stay in provisioning: processProvisioning takes it again
	}
	p.activate(ctx, d, log, start)
}

// activate moves the domain from provisioning to active.
func (p *DomainProvisioner) activate(ctx context.Context, d ports.CustomDomain, log *slog.Logger, start time.Time) {
	// Phase C: CAS transition provisioning → active (HIGH-05 fix).
	// If a concurrent Delete already moved to "removing", this CAS fails harmlessly.
	if _, err := transitionDomain(ctx, p.store, d.Domain, string(statemachine.DomainProvisioning), statemachine.DomainActivate); err != nil {
		log.Warn("domain provisioner: CAS active transition failed (domain may have been removed)", "error", err)
		return
	}

	// F-004: emit provisioning duration metric
	elapsed := time.Since(start).Seconds()
	metrics.DomainProvisioningDuration.WithLabelValues("success").Observe(elapsed)
	log.Info("domain provisioner: domain active", "duration", elapsed)
}

// processRemoving picks up domains in "removing" status and cleans them up.
func (p *DomainProvisioner) processRemoving(ctx context.Context) {
	domains, err := p.store.FindRemoving(ctx)
	if err != nil {
		p.logger.Error("domain provisioner: find removing failed", "error", err)
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		p.removeDomain(ctx, d)
	}
}

// removeDomain re-renders manifests WITHOUT the removed domain, pushes to gitops,
// then deletes the DB row. F-002 fix: uses withEnvironmentLock for render phase.
func (p *DomainProvisioner) removeDomain(ctx context.Context, d ports.CustomDomain) {
	ctx, span := otel.Tracer("loop-runtime-api").Start(ctx, "loop-runtime.api.ports.remove",
		trace.WithAttributes(
			attribute.String("loop-runtime.tenant", d.TenantID),
			attribute.String("loop-runtime.domain", d.Domain),
		))
	defer span.End()

	log := p.logger.With("domain", d.Domain, "tenant", d.TenantID, "project", d.ProjectName, "env", d.Environment)

	// A sync started on an earlier tick: one read, then the next domain.
	key := removeKeyPrefix + d.ID
	if waiting, landed, err := p.awaitSync(ctx, key, d, nil); waiting {
		switch {
		case err != nil:
			log.Warn("domain provisioner: the sync did not land on remove, pushing and syncing again next tick", "error", err)
		case landed:
			p.finishRemoval(ctx, d, log)
		}
		return
	}
	// The domain is being removed: a sync its add started no longer decides anything.
	p.forget(provisionKeyPrefix + d.ID)
	if p.deliveredChange(ctx, d, ports.DomainChangeRemove, log, time.Now()) {
		return
	}

	// Pre-check: is there an active release?
	release, err := p.releaseStore.GetActiveByEnv(ctx, d.TenantID, d.ProjectName, d.Environment)
	if err != nil {
		log.Error("domain provisioner: release lookup failed on remove", "error", err)
		return
	}
	if release == nil {
		log.Info("domain provisioner: no active release on remove, deleting row directly")
		if err := p.store.Delete(ctx, d.Domain); err != nil {
			log.Error("domain provisioner: delete failed", "error", err)
		}
		return
	}

	// Phase A: Lock → fetch + render manifests WITHOUT removed ports.
	var pushOpts deploycontracts.GitOpsPushOpts

	lockErr := p.locker.WithLock(ctx, d.TenantID, d.ProjectName, d.Environment, func(tx db.DBTX) error {
		if inFlight, err := p.releaseInFlight(ctx, d); err != nil {
			return fmt.Errorf("%w: %w", errReleaseInFlight, err)
		} else if inFlight {
			return errReleaseInFlight
		}
		// Read again under the lock: the release read before it may be superseded.
		release, err := p.releaseStore.GetActiveByEnv(ctx, d.TenantID, d.ProjectName, d.Environment)
		if err != nil || release == nil {
			return fmt.Errorf("no active release inside lock")
		}
		build, err := p.buildStore.GetByID(ctx, release.BuildID)
		if err != nil || build == nil {
			return fmt.Errorf("build lookup failed: %w", err)
		}

		apps, err := p.buildStore.GetBuildApps(ctx, release.BuildID)
		if err != nil {
			return fmt.Errorf("build apps lookup failed: %w", err)
		}
		if apps, err = p.withSavedScaling(ctx, d, apps); err != nil {
			return err
		}

		// CHG-2026-04-29-DOGFOOD iter 8 — the manifest builder now requires a
		// per-app digest (the supply-chain VAP rejects tag refs). The remove
		// flow has the same restriction as provisionDomain: the digest comes
		// from release.ImageDigest and covers Apps[0] only (per ADR-0014).
		appDigests := make(map[string]string, len(apps))
		if release.ImageDigest != nil && *release.ImageDigest != "" && len(apps) > 0 {
			appDigests[apps[0].Name] = *release.ImageDigest
		}

		// F-010: shared manifest building — excludes the domain being removed
		manifestApps, err := deploycontracts.BuildManifestApps(ctx, deploycontracts.BuildManifestAppsInput{
			RegistryURL:   p.registryURL,
			TenantID:      d.TenantID,
			ProjectID:     d.ProjectName,
			Environment:   d.Environment,
			CommitSHA:     build.CommitSHA,
			Apps:          apps,
			AppDigests:    appDigests,
			DomainStore:   p.store,
			ExcludeDomain: d.Domain,
		})
		if err != nil {
			return err
		}

		// Plan v1.2 T3.1 — propagate Render error from the domain-removal path.
		// The plan the deploy rendered with, from the same source: the pods keep
		// their PriorityClass and do not restart for a domain (#682).
		plan, err := manifests.ResolveTenantPlan(ctx, p.plans, d.TenantID)
		if err != nil {
			return err
		}
		rendered, renderErr := manifests.Render(manifests.RenderInput{
			TenantID:              d.TenantID,
			ProjectID:             d.ProjectName,
			Environment:           d.Environment,
			BuildID:               release.BuildID,
			ReleaseID:             release.ID,
			BaseDomain:            p.baseDomain,
			ClusterIssuerName:     p.clusterIssuer, // B14
			CustomDomainTLSAtEdge: p.customDomainTLSAtEdge,
			Apps:                  manifestApps,
			// argo-rollouts-progressive-delivery-plan T1.2.
			PrometheusAddress:   p.prometheusAddr,
			ProgressiveDelivery: p.progressive,
			LeanResources:       p.leanResources,
			Plan:                plan.Name,
			AppRequestBodyLimit: plan.AppRequestBodyLimit,
		})
		if renderErr != nil {
			return fmt.Errorf("manifests.Render (domain remove): %w", renderErr)
		}

		pushOpts = deploycontracts.GitOpsPushOpts{
			TenantID:      d.TenantID,
			ProjectID:     d.ProjectName,
			Environment:   d.Environment,
			Manifests:     rendered,
			BuildID:       release.BuildID,
			ReleaseID:     release.ID,
			CorrelationID: d.ID,
		}
		return p.pushUnderLock(ctx, pushOpts)
	})

	if errors.Is(lockErr, errReleaseInFlight) {
		// The release being delivered was rendered without this host.
		log.Info("domain provisioner: not pushing over a release in delivery, removing after it", "reason", lockErr)
		return // stay in removing, retry next tick
	}
	if errors.Is(lockErr, errPushFailed) {
		log.Warn("domain provisioner: gitops push failed on remove, will retry", "error", lockErr)
		return // stay in removing, retry next tick
	}
	if lockErr != nil {
		log.Error("domain provisioner: lock/render failed on remove", "error", lockErr)
		return // stay in removing, retry next tick
	}
	if p.sync != nil {
		if err := p.startSync(ctx, key, d, nil); err != nil {
			log.Warn("domain provisioner: sync after push failed on remove, will retry", "error", err)
		}
		return // stay in removing until a later tick sees the sync land
	}
	p.finishRemoval(ctx, d, log)
}

// finishRemoval deletes the domain once its host is off the cell.
func (p *DomainProvisioner) finishRemoval(ctx context.Context, d ports.CustomDomain, log *slog.Logger) {
	// v2: Delete CF zone if this was a CF-managed domain
	if d.IsCFManaged() && p.cfZone != nil {
		if err := p.cfZone.DeleteZone(ctx, *d.CFZoneID); err != nil {
			log.Warn("domain provisioner: CF zone deletion failed (non-fatal, zone may be manually cleaned)", "error", err)
		} else {
			log.Info("domain provisioner: CF zone deleted")
		}
	}

	// Gitops push succeeded — safe to delete the DB row
	if err := p.store.Delete(ctx, d.Domain); err != nil {
		log.Error("domain provisioner: delete after gitops push failed", "error", err)
		return
	}

	log.Info("domain provisioner: domain removed and cleaned up from cluster")
}
