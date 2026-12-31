// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package backgroundloops

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/environments"
	"github.com/getloopscale/loop-runtime/api/internal/orchestrationbreaker"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	"github.com/getloopscale/loop-runtime/api/internal/tenants"

	"github.com/jackc/pgx/v5/pgxpool"
)

type stubCellLister struct{}

func (stubCellLister) ListCellIDs(context.Context) ([]string, error) { return nil, nil }

func loopNames(loops []Loop) []string {
	names := make([]string, 0, len(loops))
	for _, l := range loops {
		names = append(names, l.Name)
	}
	return names
}

func buildWith(t *testing.T, d Deps) []Loop {
	t.Helper()
	d.WorkerPool = &db.PgxAdapter{}
	return Build(config.Config{BaseDomain: "example.test"}, d, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestBuildReturnsEveryLoopEitherBinaryRuns(t *testing.T) {
	// Arrange / Act
	names := loopNames(buildWith(t, Deps{}))

	// Assert — the loops the controller's hand-wired copy used to lack are present.
	want := []string{
		"build-reconcile", "build-reaper", "release-reaper", "release-convergence",
		"idempotency-cleaner", "event-pruner", "cell-metrics", "build-gc",
		"audit-log-pruner", "domain-provisioner", "domain-health-checker",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("loops = %v, want %v", names, want)
	}
}

// The provisioner is woken by the domain work channel, delivery operations end by the
// decision worker, their activations' effects run, and the rollbacks they end are counted by
// the rollback counter, only where there is a database to work on; a pool is lazy, so
// building the loops connects nothing.
func TestBuildAddsTheWorkerPoolLoopsWithAWorkerPool(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), "postgres://worker@127.0.0.1:1/loop_runtime")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	names := loopNames(Build(config.Config{BaseDomain: "example.test"}, Deps{WorkerPool: &db.PgxAdapter{Pool: pool}},
		slog.New(slog.NewTextHandler(io.Discard, nil))))

	for _, want := range []string{"domain-work-listener", "delivery-decision", "delivery-activation-effects", "delivery-rollback-counter"} {
		if !slices.Contains(names, want) {
			t.Fatalf("loops = %v, want %s with a worker pool", names, want)
		}
	}
}

func TestBuildAddsOrphanDetectorOnlyWithACellLister(t *testing.T) {
	// Arrange
	var lister deploycontracts.CellLister = stubCellLister{}

	// Act
	names := loopNames(buildWith(t, Deps{CellLister: lister}))

	// Assert
	if !slices.Contains(names, "orphan-detector") {
		t.Fatalf("loops = %v, want orphan-detector when a CellLister is wired", names)
	}
}

// A scale saved while another ArgoCD operation runs is queued, and only this
// loop syncs it once that operation ends (#686).
func TestBuildAddsTheScaleSyncLoopWithASyncClient(t *testing.T) {
	names := loopNames(buildWith(t, Deps{Sync: &orchestrationbreaker.CircuitBreakerSyncClient{}}))

	if !slices.Contains(names, "scale-sync") {
		t.Fatalf("loops = %v, want scale-sync when a sync client is wired", names)
	}
}

type stubReadinessSource struct{}

func (stubReadinessSource) ReplicasReady(context.Context) ([]environments.ReplicasReadySample, error) {
	return nil, nil
}

func TestBuildAddsTheReadinessPollerOnlyWithAReadinessSource(t *testing.T) {
	// Arrange / Act
	without := loopNames(buildWith(t, Deps{}))
	with := loopNames(buildWith(t, Deps{ReadinessSource: stubReadinessSource{}}))

	// Assert
	if slices.Contains(without, "data-plane-readiness-poller") {
		t.Errorf("loops without a source = %v, want no readiness poller", without)
	}
	if !slices.Contains(with, "data-plane-readiness-poller") {
		t.Errorf("loops with a source = %v, want the readiness poller", with)
	}
}

func TestNewReadinessSourceIsNilWhenThePollerIsOff(t *testing.T) {
	source, err := NewReadinessSource(config.Config{})
	if err != nil || source != nil {
		t.Fatalf("NewReadinessSource = (%v, %v), want (nil, nil)", source, err)
	}
}

func TestNewReadinessSourceBuildsAPrometheusSourceWhenThePollerIsOn(t *testing.T) {
	source, err := NewReadinessSource(config.Config{DataPlanePollerEnabled: true, DataPlanePollerPrometheusURL: "http://prometheus:9090"})
	if err != nil || source == nil {
		t.Fatalf("NewReadinessSource = (%v, %v), want a source", source, err)
	}
}

func TestCNAMETargetIsTheCnameLabelUnderTheBaseDomain(t *testing.T) {
	if got := CNAMETarget(config.Config{BaseDomain: "apps.example.test"}); got != "cname.apps.example.test" {
		t.Fatalf("CNAMETarget = %q", got)
	}
}

type stubObjectRemover struct{}

func (stubObjectRemover) Remove(context.Context, string, string) error { return nil }

func (stubObjectRemover) ListPage(context.Context, string, string, string, int) ([]string, error) {
	return nil, nil
}

func (stubObjectRemover) AbortUploads(context.Context, string, time.Time, func(string) bool) (int, error) {
	return 0, nil
}

// Source archives are collected by reference only where an object store is
// wired to remove them; nothing else expires them.
func TestBuildAddsTheSourceCollectorOnlyWithAnObjectRemover(t *testing.T) {
	without := loopNames(buildWith(t, Deps{}))
	with := loopNames(buildWith(t, Deps{SourceObjects: stubObjectRemover{}}))

	if slices.Contains(without, "source-archive-collector") {
		t.Errorf("loops without an object store = %v, want no collector", without)
	}
	if !slices.Contains(with, "source-archive-collector") || !slices.Contains(with, "source-archive-reconciler") {
		t.Errorf("loops with an object store = %v, want the source archive collector and reconciler", with)
	}
	if slices.Contains(without, "source-archive-reconciler") {
		t.Errorf("loops without an object store = %v, want no reconciler", without)
	}
}

// The build reconcile reads on the background pool whether a READY release was delivered
// through the outbox; without it a build whose process stopped after the deploy committed
// would wait on its release and fail at the attempt cap.
func TestReconcileLoopReadsDeliveredReleasesOnTheWorkerPool(t *testing.T) {
	// Arrange
	worker := &db.PgxAdapter{}
	d := Deps{WorkerPool: worker}

	// Act
	loop := newReconcileLoop(config.Config{BaseDomain: "example.test"}, d, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Assert
	outbox, ok := loop.DeliveredReleases().(*store.PostgresDeliveryOutbox)
	if !ok || outbox.DB != worker {
		t.Fatalf("delivered releases = %#v, want the delivery outbox on the worker pool", loop.DeliveredReleases())
	}
}

type stubSBOMCredentials struct{}

func (stubSBOMCredentials) PushCredential(context.Context, string) ([]byte, error) { return nil, nil }

// Only a binary that wires the scans and the credentials runs the SBOM reconciler: the API
// does, a cell's controller does not.
func TestBuildAddsTheSBOMReconcilerOnlyWithScansAndCredentials(t *testing.T) {
	without := loopNames(buildWith(t, Deps{}))
	with := loopNames(buildWith(t, Deps{SBOMScans: &argo.WorkflowSubmitter{}, SBOMCredentials: stubSBOMCredentials{}}))

	if slices.Contains(without, "sbom-reconciler") {
		t.Errorf("loops without scans = %v, want no SBOM reconciler", without)
	}
	if !slices.Contains(with, "sbom-reconciler") {
		t.Errorf("loops with scans = %v, want the SBOM reconciler", with)
	}
}

type stubProjectDeleter struct{ projects.Deleter }
type stubProjectDeletions struct{ tenants.ProjectDeletions }
type stubTenantObjects struct{ tenants.TenantObject }

// A deleted team is deleted by the tenant deletion worker (#874), which needs the project
// deletion worker to carry out the deletions it opens and the Tenant objects to delete: it
// runs with all three, and without any of them a team would wait for ever.
func TestBuildRunsTheTenantDeletionWorkerOnlyWithWhatItNeeds(t *testing.T) {
	all := Deps{ProjectDeleter: stubProjectDeleter{}, TenantProjectDeletions: stubProjectDeletions{}, TenantObjects: stubTenantObjects{}}
	if names := loopNames(buildWith(t, all)); !slices.Contains(names, "tenant-deletion") {
		t.Fatalf("loops = %v, want tenant-deletion", names)
	}
	for name, d := range map[string]Deps{
		"no project deleter":   {TenantProjectDeletions: stubProjectDeletions{}, TenantObjects: stubTenantObjects{}},
		"no project deletions": {ProjectDeleter: stubProjectDeleter{}, TenantObjects: stubTenantObjects{}},
		"no Tenant objects":    {ProjectDeleter: stubProjectDeleter{}, TenantProjectDeletions: stubProjectDeletions{}},
	} {
		if names := loopNames(buildWith(t, d)); slices.Contains(names, "tenant-deletion") {
			t.Errorf("%s: loops = %v, want no tenant-deletion", name, names)
		}
	}
}

// An install without a delivery plane deletes teams too (#874): it has no projects and no
// Tenant objects, and its housekeeping runs the tenant deletion worker.
func TestAnInstallWithoutADeliveryPlaneRunsTheTenantDeletionWorker(t *testing.T) {
	names := loopNames(BuildHousekeeping(Deps{
		WorkerPool:             &db.PgxAdapter{},
		TenantProjectDeletions: tenants.NoDeliveryPlane{}, TenantObjects: tenants.NoDeliveryPlane{},
	}, slog.New(slog.NewTextHandler(io.Discard, nil))))
	if !slices.Contains(names, "tenant-deletion") {
		t.Fatalf("housekeeping loops = %v, want tenant-deletion", names)
	}
}
