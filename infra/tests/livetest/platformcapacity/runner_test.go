// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platformcapacity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeTenants struct {
	mu         sync.Mutex
	created    []Tenant
	deleted    []string
	failDelete bool
}

func (f *fakeTenants) Create(_ context.Context, index int) (Tenant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := Tenant{Index: index, Email: fmt.Sprintf("t%02d@example.test", index), IdentityID: fmt.Sprintf("id-%d", index), TenantID: fmt.Sprintf("tenant-%d", index)}
	f.created = append(f.created, t)
	return t, nil
}

func (f *fakeTenants) Delete(ctx context.Context, t Tenant) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDelete {
		return errors.New("DELETE /api/v1/tenants answered HTTP 500")
	}
	f.deleted = append(f.deleted, t.TenantID)
	return nil
}

type fakeDeployer struct {
	mu       sync.Mutex
	clock    *fakeClock
	deployed []string
	// by is the tenant of each deploy, in the order of deployed.
	by      []string
	deleted []string
	// outcome decides each deploy from its project and how many apps exist with it.
	outcome func(ctx context.Context, project string, nth int) DeployResult
}

func (f *fakeDeployer) Deploy(ctx context.Context, t Tenant, project string) DeployResult {
	f.mu.Lock()
	f.deployed, f.by = append(f.deployed, project), append(f.by, t.TenantID)
	nth := len(f.deployed)
	f.mu.Unlock()
	f.clock.Advance(10 * time.Second)
	if f.outcome != nil {
		return f.outcome(ctx, project, nth)
	}
	return DeployResult{OK: true, URL: "https://" + project + ".apps.example.test", TimeToActive: 4 * time.Minute, Build: 3 * time.Minute, Release: time.Minute}
}

func (f *fakeDeployer) DeleteProject(ctx context.Context, _ Tenant, project string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, project)
	return nil
}

type fakeSampler struct {
	clock *fakeClock
	nodes func() int
	path  []DeployPathMeasure
	// cells, when set, adds a cluster per cell with that much free CPU of 6 cores.
	cells map[string]float64
	// pools is what the clusters' NodePools read as.
	pools []ClusterNodePools
}

func (f *fakeSampler) NodePools(context.Context) []ClusterNodePools { return f.pools }

func (f *fakeSampler) DeployPath(context.Context, time.Duration) []DeployPathMeasure { return f.path }

// footprintSampler adds the containers of the app pods to a fakeSampler: one pod, with an app
// container and a sidecar, for every app the fake deployed, on cell-0.
type footprintSampler struct {
	*fakeSampler
	deployer *fakeDeployer
	windows  []LoadWindow
}

func (f *footprintSampler) AppContainers(_ context.Context, w LoadWindow) (AppPods, error) {
	f.windows = append(f.windows, w)
	f.deployer.mu.Lock()
	defer f.deployer.mu.Unlock()
	var out []ContainerUsage
	for i, project := range f.deployer.deployed {
		pod, tenant := "pod-"+project, f.deployer.by[i]
		app := measured("cell-0", pod, "app", tenant, 0.1, 64<<20, 0.01, 0.02, 40<<20)
		sidecar := measured("cell-0", pod, SidecarContainer, tenant, 0.01, 32<<20, 0.002, 0.004, 15<<20)
		app.Project, sidecar.Project = project, project
		out = append(out, app, sidecar)
	}
	return podsOf(out), nil
}

func (f *fakeSampler) Sample(context.Context) (Sample, error) {
	n := 3
	if f.nodes != nil {
		n = f.nodes()
	}
	if f.cells != nil {
		var clusters []ClusterSample
		for _, name := range []string{"cell-0", "cell-1"} {
			if free, ok := f.cells[name]; ok {
				clusters = append(clusters, ClusterSample{Name: name, Nodes: 1, InstanceTypes: map[string]int{"m7i.large": 1},
					CPUAllocatable: 6, CPURequested: 6 - free, MemoryAllocatable: 8e9, PodsAllocatable: 58})
			}
		}
		return Sample{At: f.clock.Now(), Clusters: clusters}, nil
	}
	return Sample{At: f.clock.Now(), Clusters: []ClusterSample{{
		Name: "cell-0", Nodes: n, InstanceTypes: map[string]int{"m7i.large": n},
		CPUAllocatable: 2 * float64(n), CPURequested: 1, MemoryAllocatable: 8e9 * float64(n), MemoryRequested: 1e9,
		PodsAllocatable: 110 * n, PodsRunning: 20,
	}}}, nil
}

type fakeLoad struct {
	clock  *fakeClock
	result func(apps int) LoadResult
	seen   []int
}

func (f *fakeLoad) Drive(_ context.Context, urls []string, rps float64, d time.Duration) LoadResult {
	f.seen = append(f.seen, len(urls))
	f.clock.Advance(d)
	if f.result != nil {
		return f.result(len(urls))
	}
	return LoadResult{Apps: len(urls), Requests: int64(rps * d.Seconds()), Latency: Summary{Count: 10, P50: 30 * time.Millisecond, P95: 90 * time.Millisecond, P99: 200 * time.Millisecond}}
}

type harness struct {
	cfg      Config
	clock    *fakeClock
	tenants  *fakeTenants
	deployer *fakeDeployer
	sampler  *fakeSampler
	load     *fakeLoad
	ledger   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg, err := ConfigFromEnv(envOf(map[string]string{"LOOP_RUNTIME_CAPACITY_STEPS": "2,5,9", "LOOP_RUNTIME_CAPACITY_APPS_PER_TENANT": "3"}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Prices = map[string]float64{"m7i.large": 0.1}
	cfg.Caps.MaxCostUSD = 40
	clock := &fakeClock{now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	return &harness{
		cfg: cfg, clock: clock, tenants: &fakeTenants{}, deployer: &fakeDeployer{clock: clock},
		sampler: &fakeSampler{clock: clock}, load: &fakeLoad{clock: clock},
		ledger: filepath.Join(t.TempDir(), "ledger.json"),
	}
}

func (h *harness) run(ctx context.Context) Report {
	return Run(ctx, h.cfg, Deps{Tenants: h.tenants, Deployer: h.deployer, Sampler: h.sampler, Load: h.load, Clock: h.clock.Now, LedgerPath: h.ledger, Log: func(string, ...any) {}})
}

func TestRun_RampsEveryStepWhileTheSLOsHoldAndCleansUp(t *testing.T) {
	h := newHarness(t)
	report := h.run(context.Background())

	var apps []int
	for _, step := range report.Steps {
		apps = append(apps, step.Apps)
		if !step.WithinSLO {
			t.Errorf("step %d breached %v", step.Apps, step.Breaches)
		}
	}
	if !slices.Equal(apps, []int{2, 5, 9}) || report.MaxAppsWithinSLO != 9 || report.StopReason != StopCompleted {
		t.Errorf("steps %v, max %d, stop %q", apps, report.MaxAppsWithinSLO, report.StopReason)
	}
	// The ramp adds to what runs: 9 apps in all, three to a tenant, each on its own project.
	if len(h.deployer.deployed) != 9 || len(h.tenants.created) != 3 {
		t.Errorf("deployed %v on %d tenants", h.deployer.deployed, len(h.tenants.created))
	}
	if !slices.Equal(h.load.seen, []int{2, 5, 9}) {
		t.Errorf("the load reached %v apps, want every running app at each step", h.load.seen)
	}
	if report.Steps[1].Tenants != 2 || report.Steps[2].Deploys != 4 {
		t.Errorf("step 2 has %d tenants, step 3 %d deploys", report.Steps[1].Tenants, report.Steps[2].Deploys)
	}
	slices.Sort(h.deployer.deleted)
	deployed := slices.Clone(h.deployer.deployed)
	slices.Sort(deployed)
	if !slices.Equal(h.deployer.deleted, deployed) || len(h.tenants.deleted) != 3 {
		t.Errorf("cleanup deleted projects %v and tenants %v", h.deployer.deleted, h.tenants.deleted)
	}
	if !report.Cleanup.Complete || report.CostUSD <= 0 {
		t.Errorf("cleanup %+v, cost %v", report.Cleanup, report.CostUSD)
	}
}

func TestRun_StopsAtTheFirstStepThatBreachesAndNamesWhatSaturated(t *testing.T) {
	h := newHarness(t)
	h.load.result = func(apps int) LoadResult {
		r := LoadResult{Apps: apps, Requests: 1000, Latency: Summary{Count: 1000, P50: 50 * time.Millisecond, P95: 100 * time.Millisecond, P99: 200 * time.Millisecond}}
		if apps >= 5 {
			r.Latency.P99 = 4 * time.Second
		}
		return r
	}
	report := h.run(context.Background())

	if len(report.Steps) != 2 || report.Steps[1].WithinSLO || report.MaxAppsWithinSLO != 2 {
		t.Fatalf("steps %+v, max %d", report.Steps, report.MaxAppsWithinSLO)
	}
	if !strings.HasPrefix(report.StopReason, StopSLOBreach) || report.FirstSaturation == nil || report.FirstSaturation.Resource != "edge latency" {
		t.Errorf("stop %q, saturation %+v", report.StopReason, report.FirstSaturation)
	}
	if len(h.deployer.deployed) != 5 {
		t.Errorf("deployed %d apps; nothing past the breaching step", len(h.deployer.deployed))
	}
}

func TestRun_APlanRefusalIsAFailedDeployWithItsClass(t *testing.T) {
	h := newHarness(t)
	h.deployer.outcome = func(_ context.Context, project string, nth int) DeployResult {
		if nth > 4 {
			return DeployResult{Phase: "create-project", HTTPStatus: 402, Error: "HTTP 402 projects-exceed-plan", Class: FailurePlanLimit}
		}
		return DeployResult{OK: true, URL: "https://" + project, TimeToActive: time.Minute}
	}
	report := h.run(context.Background())

	last := report.Steps[len(report.Steps)-1]
	if last.Apps != 5 || last.DeploySucceeded != 2 || last.DeployFailures[FailurePlanLimit] != 1 || last.WithinSLO {
		t.Fatalf("last step %+v", last)
	}
	if report.FirstSaturation == nil || report.FirstSaturation.Resource != "plan limit (HTTP 402)" {
		t.Errorf("saturation %+v", report.FirstSaturation)
	}
}

func TestRun_StopsBeforeAStepItCannotPayFor(t *testing.T) {
	h := newHarness(t)
	h.cfg.Caps.MaxCostUSD = 1
	h.cfg.Prices = map[string]float64{"m7i.large": 2} // 6 US$ an hour with three nodes
	report := h.run(context.Background())

	if !strings.HasPrefix(report.StopReason, StopCostBudget) {
		t.Fatalf("stop %q after steps %+v", report.StopReason, report.Steps)
	}
	if len(report.Steps) == 3 {
		t.Error("every step ran past the cost cap")
	}
	if !report.Cleanup.Complete {
		t.Errorf("cleanup %+v", report.Cleanup)
	}
}

func TestRun_StopsWhenTheNodesPassTheirCap(t *testing.T) {
	h := newHarness(t)
	h.cfg.Caps.MaxNodes = 5
	h.sampler.nodes = func() int { return 3 + len(h.deployer.deployed) }
	report := h.run(context.Background())

	if !strings.HasPrefix(report.StopReason, StopNodeCap) || len(report.Steps) > 2 {
		t.Errorf("stop %q after %d steps", report.StopReason, len(report.Steps))
	}
}

func TestRun_StopsWhenTheTimeBudgetWouldBeSpent(t *testing.T) {
	h := newHarness(t)
	h.cfg.Caps.MaxDuration = 12 * time.Minute // a step is about 5 minutes of load and its deploys
	report := h.run(context.Background())

	if !strings.HasPrefix(report.StopReason, StopTimeBudget) || len(report.Steps) != 2 {
		t.Errorf("stop %q after %d steps", report.StopReason, len(report.Steps))
	}
}

// A run that is stopped from outside (the job's limit, a cancel) still deletes what it made,
// with a context of its own.
func TestRun_CleansUpWhenTheRunIsCancelledMidStep(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.deployer.outcome = func(ctx context.Context, project string, nth int) DeployResult {
		if nth == 4 {
			cancel()
		}
		if ctx.Err() != nil {
			return DeployResult{Phase: "build", Error: ctx.Err().Error()}
		}
		return DeployResult{OK: true, URL: "https://" + project, TimeToActive: time.Minute}
	}
	report := h.run(ctx)

	if report.StopReason != StopInterrupted {
		t.Errorf("stop %q", report.StopReason)
	}
	// A project still queued when the run stopped is in the ledger and deleted too; the API
	// answers 404 for it, which counts as deleted.
	missing := slices.DeleteFunc(slices.Clone(h.deployer.deployed), func(p string) bool { return slices.Contains(h.deployer.deleted, p) })
	if len(missing) > 0 || len(h.tenants.deleted) != len(h.tenants.created) || !report.Cleanup.Complete {
		t.Errorf("deployed %v, deleted %v; tenants %d created, %d deleted; cleanup %+v",
			h.deployer.deployed, h.deployer.deleted, len(h.tenants.created), len(h.tenants.deleted), report.Cleanup)
	}
}

func TestRun_ACleanupThatFailsSaysWhatIsLeft(t *testing.T) {
	h := newHarness(t)
	h.tenants.failDelete = true
	report := h.run(context.Background())

	if report.Cleanup.Complete || len(report.Cleanup.Left) != 3 || !strings.Contains(report.Cleanup.Left[0], "tenant-") {
		t.Errorf("cleanup %+v", report.Cleanup)
	}
}

// The ledger names everything the run created, as it creates it, so what a lost machine left
// can be found; it holds no credential.
func TestRun_TheLedgerNamesWhatWasCreatedAndNoToken(t *testing.T) {
	h := newHarness(t)
	h.deployer.outcome = func(_ context.Context, project string, nth int) DeployResult {
		raw, err := os.ReadFile(h.ledger)
		if err != nil {
			t.Fatalf("no ledger while deploying %s: %v", project, err)
		}
		if !strings.Contains(string(raw), project) {
			t.Errorf("the ledger does not name %s before its deploy:\n%s", project, raw)
		}
		return DeployResult{OK: true, URL: "https://" + project, TimeToActive: time.Minute}
	}
	_ = h.run(context.Background())

	raw, err := os.ReadFile(h.ledger)
	if err != nil {
		t.Fatal(err)
	}
	var ledger Ledger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		t.Fatal(err)
	}
	if len(ledger.Tenants) != 3 || len(ledger.Projects) != 9 || strings.Contains(string(raw), "token") {
		t.Errorf("ledger %s", raw)
	}
}

// Each step keeps the footprint of the run's app pods over its load, and the report names the
// commit it measured.
func TestRun_KeepsEachStepsFootprintAndTheCommit(t *testing.T) {
	h := newHarness(t)
	h.cfg.Commit = "0123456789abcdef0123456789abcdef01234567"
	h.cfg.CellNames = []string{"cell-0"}
	sampler := &footprintSampler{fakeSampler: h.sampler, deployer: h.deployer}
	var loadStarts, loadEnds []time.Time
	load := &endRecordingLoad{LoadDriver: h.load, now: h.clock.Now, starts: &loadStarts, ends: &loadEnds, clock: h.clock}
	report := Run(context.Background(), h.cfg, Deps{Tenants: h.tenants, Deployer: h.deployer, Sampler: sampler, Load: load, Clock: h.clock.Now, LedgerPath: h.ledger, Log: func(string, ...any) {}})
	if report.Commit != h.cfg.Commit {
		t.Errorf("the report names commit %q", report.Commit)
	}
	if len(report.Steps) != 3 {
		t.Fatalf("steps = %d", len(report.Steps))
	}
	for i, want := range h.cfg.Steps {
		f := report.Steps[i].Footprint
		if f == nil || f.Pods != want || f.Sidecar.Containers != want || !f.Proof {
			t.Errorf("step %d footprint = %+v, want %d pods each with its sidecar", report.Steps[i].Apps, f, want)
		}
	}
	if len(sampler.windows) != len(loadEnds) {
		t.Fatalf("%d footprints for %d loads", len(sampler.windows), len(loadEnds))
	}
	for i, w := range sampler.windows {
		if span := loadEnds[i].Sub(loadStarts[i]); w.Duration != span || !w.End.Equal(loadEnds[i]) {
			t.Errorf("the footprint was read over %s up to %s, want the load's %s up to its end %s", w.Duration, w.End, span, loadEnds[i])
		}
	}
}

// endRecordingLoad keeps the time each load started and ended. It ends 9 seconds after its
// duration, as a load does when its last answers are slow, and returns 20ms after that.
type endRecordingLoad struct {
	LoadDriver
	now          func() time.Time
	starts, ends *[]time.Time
	clock        *fakeClock
}

func (l *endRecordingLoad) Drive(ctx context.Context, urls []string, rps float64, d time.Duration) LoadResult {
	*l.starts = append(*l.starts, l.now())
	r := l.LoadDriver.Drive(ctx, urls, rps, d)
	l.clock.Advance(9 * time.Second)
	r.Duration = d + 9*time.Second
	*l.ends = append(*l.ends, l.now())
	// The summary after the last answer is not load.
	l.clock.Advance(20 * time.Millisecond)
	return r
}
