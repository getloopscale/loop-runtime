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
	"sync"
	"time"
)

// Tenant is a team the run signed up. Handle is what the binding needs to act as it (its
// session and token); it is never written anywhere.
type Tenant struct {
	Index      int    `json:"index"`
	Email      string `json:"email"`
	IdentityID string `json:"identity_id"`
	TenantID   string `json:"tenant_id"`
	Handle     any    `json:"-"`
}

// Tenants signs teams up and deletes them with their identity.
type Tenants interface {
	Create(ctx context.Context, index int) (Tenant, error)
	Delete(ctx context.Context, t Tenant) error
}

// DeployResult is one app deployed from nothing: its project, its source, its build, its
// release ACTIVE and its URL answering 200.
type DeployResult struct {
	OK  bool   `json:"ok"`
	URL string `json:"url,omitempty"`
	// Phase is where a failed deploy stopped; HTTPStatus the API's answer there, 0 when
	// there was none; Class its ClassifyFailure.
	Phase      string `json:"phase,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Error      string `json:"error,omitempty"`
	Class      string `json:"class,omitempty"`
	// TimeToActive runs from the upload to the first 200 on the public URL; Build from the
	// submit to the build's success; Release from there to the release ACTIVE.
	TimeToActive time.Duration `json:"time_to_active,omitempty"`
	Build        time.Duration `json:"build,omitempty"`
	Release      time.Duration `json:"release,omitempty"`
}

// Deployer deploys one app to a project of its own, and deletes the project.
type Deployer interface {
	Deploy(ctx context.Context, t Tenant, project string) DeployResult
	DeleteProject(ctx context.Context, t Tenant, project string) error
}

// ClusterSample is one cluster at one time. PodsPending counts the pods the scheduler
// could not place (PodScheduled false, Unschedulable).
type ClusterSample struct {
	Name           string         `json:"name"`
	Nodes          int            `json:"nodes"`
	InstanceTypes  map[string]int `json:"instance_types,omitempty"`
	CPUAllocatable float64        `json:"cpu_allocatable_cores"`
	CPURequested   float64        `json:"cpu_requested_cores"`
	// CPUReachableFree is the CPU a cell can reach, as placement measures it: its app nodes
	// plus its NodePools' unprovisioned limits, less what its pods request and what waits for
	// a node (the loop-runtime-cells recorded series). Nil where the store has none.
	CPUReachableFree  *float64 `json:"cpu_reachable_free_cores,omitempty"`
	MemoryAllocatable float64  `json:"memory_allocatable_bytes"`
	MemoryRequested   float64  `json:"memory_requested_bytes"`
	PodsAllocatable   int      `json:"pods_allocatable"`
	PodsRunning       int      `json:"pods_running"`
	PodsPending       int      `json:"pods_unschedulable"`
	// MaxPodsPerNode is the largest pod allocatable of a node: the CNI's limit, observed.
	MaxPodsPerNode int `json:"max_pods_per_node,omitempty"`
	// Source says where the numbers came from: the metrics store, or kubectl where the
	// store had no series for the cluster.
	Source string `json:"source"`
	Error  string `json:"error,omitempty"`
}

// Sample is every cluster at one time.
type Sample struct {
	At       time.Time       `json:"at"`
	Clusters []ClusterSample `json:"clusters"`
}

// Nodes is the node count of all the clusters.
func (s Sample) Nodes() int {
	n := 0
	for _, c := range s.Clusters {
		n += c.Nodes
	}
	return n
}

// Sampler reads the clusters.
type Sampler interface {
	Sample(ctx context.Context) (Sample, error)
}

// LoadDriver puts a load on the apps.
type LoadDriver interface {
	Drive(ctx context.Context, urls []string, rps float64, d time.Duration) LoadResult
}

// Deps binds a run to an environment, or to the doubles of a test.
type Deps struct {
	Tenants  Tenants
	Deployer Deployer
	Sampler  Sampler
	Load     LoadDriver
	Clock    func() time.Time
	// LedgerPath is where the run keeps the list of what it created (Ledger).
	LedgerPath string
	Log        func(format string, args ...any)
}

// StepResult is one step of the ramp.
type StepResult struct {
	// Apps is the step's app count, Running those that serve, Tenants the teams.
	Apps    int `json:"apps"`
	Running int `json:"running"`
	Tenants int `json:"tenants"`
	// Deploys are the deploys this step added, DeploySucceeded those that ended ACTIVE
	// and serving.
	Deploys           int            `json:"deploys"`
	DeploySucceeded   int            `json:"deploy_succeeded"`
	DeploySuccessRate float64        `json:"deploy_success_rate"`
	DeployFailures    map[string]int `json:"deploy_failures,omitempty"`
	FailureExamples   []string       `json:"failure_examples,omitempty"`
	TimeToActive      Summary        `json:"time_to_active"`
	Build             Summary        `json:"build"`
	Release           Summary        `json:"release"`
	Edge              LoadResult     `json:"edge"`
	// Clusters is the sample taken at the end of the step's load, when it holds the most.
	Clusters          []ClusterSample     `json:"clusters"`
	Nodes             int                 `json:"nodes"`
	Duration          time.Duration       `json:"duration"`
	CumulativeCostUSD float64             `json:"cumulative_cost_usd"`
	Breaches          []string            `json:"breaches,omitempty"`
	Saturation        *Saturation         `json:"saturation,omitempty"`
	DeployPath        []DeployPathMeasure `json:"deploy_path,omitempty"`
	Cells             []CellPlacement     `json:"cells,omitempty"`
	// Footprint is the CPU and memory of the run's app pods over the step's load, per
	// container role, the in-flight sidecar apart (FootprintSampler).
	Footprint *StepFootprint `json:"footprint,omitempty"`
	// PlacementRules is how many tenants the platform placed during the step, by the rule
	// that chose their cell (loop_runtime_placement_decisions_total): usage, tenant_count or
	// tenant_count_fallback. None when the store cannot tell, or a counter was reset.
	PlacementRules map[string]float64 `json:"placement_rules,omitempty"`
	// Imbalance is why the run stops on the cells' balance (PlacementImbalance), or "".
	Imbalance string `json:"placement_imbalance,omitempty"`
	WithinSLO bool   `json:"within_slo"`
	// Aborted says why the step did not finish: a cap, or the run being stopped.
	Aborted string `json:"aborted,omitempty"`
}

// The reasons a run stops.
const (
	StopCompleted      = "completed: every step ran within its objectives"
	StopSLOBreach      = "slo breach"
	StopCostBudget     = "cost budget"
	StopTimeBudget     = "time budget"
	StopNodeCap        = "node cap"
	StopGenerator      = "load generator saturated"
	StopInterrupted    = "interrupted"
	StopSetupFailed    = "setup failed"
	stopReasonUnset    = ""
	sampleRetryTimeout = 2 * time.Minute
)

// CleanupResult is what the end of the run deleted, and what it could not.
type CleanupResult struct {
	ProjectsDeleted int      `json:"projects_deleted"`
	TenantsDeleted  int      `json:"tenants_deleted"`
	Left            []string `json:"left,omitempty"`
	Complete        bool     `json:"complete"`
}

// Report is a whole run.
type Report struct {
	// Commit is the full SHA of the installed commit the run measured.
	Commit           string        `json:"commit"`
	StartedAt        time.Time     `json:"started_at"`
	EndedAt          time.Time     `json:"ended_at"`
	Config           Config        `json:"config"`
	Steps            []StepResult  `json:"steps"`
	MaxAppsWithinSLO int           `json:"max_apps_within_slo"`
	StopReason       string        `json:"stop_reason"`
	FirstSaturation  *Saturation   `json:"first_saturation,omitempty"`
	CostUSD          float64       `json:"cost_usd_estimate"`
	CostHourlyUSD    float64       `json:"cost_hourly_usd_estimate"`
	UnpricedTypes    []string      `json:"unpriced_instance_types,omitempty"`
	Cleanup          CleanupResult `json:"cleanup"`
	// Baseline is the clusters before the first deploy.
	Baseline *Sample `json:"baseline,omitempty"`
	// NodePools is the Karpenter NodePools of every cluster when the run began, as the
	// clusters hold them; nil when the sampler cannot read them.
	NodePools []ClusterNodePools `json:"node_pools"`
}

// Ledger is what the run created, written as it creates it, so what a lost run left can
// be found and deleted. It names identities, teams and projects, never a credential.
type Ledger struct {
	Tenants  []Tenant        `json:"tenants"`
	Projects []LedgerProject `json:"projects"`
}

// LedgerProject is one project of the run.
type LedgerProject struct {
	Tenant  int    `json:"tenant"`
	Project string `json:"project"`
}

// ProjectName is the project of the run's app number i, from 0. Short, so the environment
// namespace loop-runtime-<tenant>-<project>-<environment> stays within 63 characters.
func ProjectName(i int) string { return fmt.Sprintf("cap%03d", i) }

// run is the state of one Run.
type run struct {
	cfg     Config
	deps    Deps
	meter   *CostMeter
	started time.Time

	mu       sync.Mutex
	ledger   Ledger
	tenants  []Tenant
	urls     []string     // the public URL of every app that serves
	running  []RunningApp // every app that serves, in the order of urls
	lastSamp Sample
	// rules is the last reading of the placement decisions by rule, nil when unknown.
	rules map[string]float64
	stop  string // set by the guard when a cap is passed
	// baseline is the clusters before the first deploy: a resource the load did not move
	// is not what saturated (FindSaturation).
	baseline *Sample
}

// Run ramps the apps through cfg.Steps and returns what each step measured. It stops at
// the first step that breaches an objective, before a step it cannot pay for or finish in
// time, when the clusters pass the node cap, or when ctx ends; whatever happens, it then
// deletes every project and tenant it created, with a context of its own bounded by
// cfg.Caps.CleanupBudget.
func Run(ctx context.Context, cfg Config, deps Deps) Report {
	if deps.Clock == nil {
		deps.Clock = time.Now
	}
	if deps.Log == nil {
		deps.Log = func(string, ...any) {}
	}
	r := &run{cfg: cfg, deps: deps, meter: NewCostMeter(cfg.Prices, cfg.DefaultNodeUSDPerHour, cfg.ControlPlaneUSDPerHour), started: deps.Clock()}
	report := Report{Commit: cfg.Commit, StartedAt: r.started, Config: cfg}
	if np, ok := deps.Sampler.(NodePoolSampler); ok {
		poolCtx, cancel := context.WithTimeout(ctx, sampleRetryTimeout)
		report.NodePools = np.NodePools(poolCtx)
		cancel()
	}

	report.StopReason = r.ramp(ctx, &report)
	for _, step := range report.Steps {
		if step.Saturation != nil && report.FirstSaturation == nil {
			report.FirstSaturation = step.Saturation
		}
	}
	report.Cleanup = r.cleanup()
	if s, err := r.sample(context.Background()); err == nil {
		r.meter.Observe(s)
	}
	report.CostUSD = r.meter.Spent()
	report.CostHourlyUSD = r.meter.Rate()
	report.UnpricedTypes = r.meter.Unpriced()
	report.EndedAt = deps.Clock()
	return report
}

func (r *run) elapsed() time.Duration { return r.deps.Clock().Sub(r.started) }

func (r *run) ramp(ctx context.Context, report *Report) string {
	if s, err := r.sample(ctx); err != nil {
		return fmt.Sprintf("%s: the clusters could not be read: %v", StopSetupFailed, err)
	} else {
		report.Baseline = &s
		r.baseline = &s
		r.rules = r.readPlacementRules(ctx)
		if reason := r.overCaps(s); reason != "" {
			return reason
		}
	}
	guardCtx, stopGuard := context.WithCancel(ctx)
	defer stopGuard()
	stepCtx, abortSteps := context.WithCancel(ctx)
	defer abortSteps()
	go r.guard(guardCtx, abortSteps)

	var last *StepResult
	var lastDeployWave time.Duration
	for _, target := range r.cfg.Steps {
		if err := ctx.Err(); err != nil {
			return StopInterrupted
		}
		if reason := r.stopReason(); reason != "" {
			return reason
		}
		// What the next step will take: its deploys at the pace of the last wave, then its load.
		// The first step's deploys have no pace yet; the guard stops it if it runs over.
		estimate := r.cfg.Load.Duration
		if last != nil {
			added := target - last.Apps
			estimate = time.Duration(float64(lastDeployWave)*float64(added)/float64(max(last.Deploys, 1))) + r.cfg.Load.Duration
		}
		if r.elapsed()+estimate > r.cfg.Caps.MaxDuration {
			return fmt.Sprintf("%s: the step of %d apps would take about %s, and %s of %s are spent",
				StopTimeBudget, target, estimate.Round(time.Minute), r.elapsed().Round(time.Minute), r.cfg.Caps.MaxDuration)
		}
		if projected := r.meter.Projected(estimate); projected > r.cfg.Caps.MaxCostUSD {
			return fmt.Sprintf("%s: the step of %d apps would bring the estimate to US$ %.2f, over the cap of US$ %.2f",
				StopCostBudget, target, projected, r.cfg.Caps.MaxCostUSD)
		}

		step, wave := r.step(stepCtx, target)
		report.Steps = append(report.Steps, step)
		if step.Aborted != "" {
			if ctx.Err() != nil {
				return StopInterrupted
			}
			return step.Aborted
		}
		if step.Imbalance != "" {
			return step.Imbalance
		}
		if GeneratorSaturated(step.Edge) {
			return fmt.Sprintf("%s at %d apps: %d of %d requests could not be sent on time",
				StopGenerator, target, step.Edge.Dropped, step.Edge.Requests+step.Edge.Dropped)
		}
		if !step.WithinSLO {
			return fmt.Sprintf("%s at %d apps", StopSLOBreach, target)
		}
		report.MaxAppsWithinSLO = target
		last, lastDeployWave = &report.Steps[len(report.Steps)-1], wave
	}
	return StopCompleted
}

// guard samples the clusters every SampleInterval, for the cost and the node cap, and
// aborts the step in progress when a cap is passed.
func (r *run) guard(ctx context.Context, abort context.CancelFunc) {
	ticker := time.NewTicker(r.cfg.SampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s, err := r.sample(ctx)
		if err != nil {
			r.deps.Log("the clusters could not be read: %v", err)
			continue
		}
		if reason := r.overCaps(s); reason != "" {
			abort()
			return
		}
	}
}

// sample reads the clusters and feeds the cost meter.
func (r *run) sample(ctx context.Context) (Sample, error) {
	ctx, cancel := context.WithTimeout(ctx, sampleRetryTimeout)
	defer cancel()
	s, err := r.deps.Sampler.Sample(ctx)
	if err != nil {
		return Sample{}, err
	}
	if s.At.IsZero() {
		s.At = r.deps.Clock()
	}
	r.meter.Observe(s)
	r.mu.Lock()
	r.lastSamp = s
	r.mu.Unlock()
	return s, nil
}

// overCaps records and returns the cap a sample passed, or "".
func (r *run) overCaps(s Sample) string {
	reason := ""
	switch {
	case s.Nodes() > r.cfg.Caps.MaxNodes:
		reason = fmt.Sprintf("%s: the clusters have %d nodes, over the cap of %d", StopNodeCap, s.Nodes(), r.cfg.Caps.MaxNodes)
	case r.meter.Spent() > r.cfg.Caps.MaxCostUSD:
		reason = fmt.Sprintf("%s: US$ %.2f spent, over the cap of US$ %.2f", StopCostBudget, r.meter.Spent(), r.cfg.Caps.MaxCostUSD)
	case r.elapsed() > r.cfg.Caps.MaxDuration:
		reason = fmt.Sprintf("%s: %s spent, the cap is %s", StopTimeBudget, r.elapsed().Round(time.Minute), r.cfg.Caps.MaxDuration)
	}
	if reason != "" {
		r.mu.Lock()
		if r.stop == stopReasonUnset {
			r.stop = reason
		}
		r.mu.Unlock()
	}
	return reason
}

func (r *run) stopReason() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stop
}

// step brings the apps to target, puts the load on all of them and measures. It returns
// the step and how long its deploys took.
func (r *run) step(ctx context.Context, target int) (StepResult, time.Duration) {
	began := r.deps.Clock()
	r.mu.Lock()
	first := len(r.ledger.Projects)
	r.mu.Unlock()
	step := StepResult{Apps: target, Deploys: target - first, DeployFailures: map[string]int{}}
	r.deps.Log("step of %d apps: deploying %d", target, step.Deploys)

	results, err := r.deployRange(ctx, first, target)
	wave := r.deps.Clock().Sub(began)
	var toActive, builds, releases []time.Duration
	for _, res := range results {
		if res.OK {
			step.DeploySucceeded++
			toActive, builds, releases = append(toActive, res.TimeToActive), append(builds, res.Build), append(releases, res.Release)
			continue
		}
		class := res.Class
		if class == "" {
			class = ClassifyFailure(res.Phase, res.HTTPStatus, res.Error)
		}
		step.DeployFailures[class]++
		if len(step.FailureExamples) < 5 {
			step.FailureExamples = append(step.FailureExamples, fmt.Sprintf("%s: %s", res.Phase, res.Error))
		}
	}
	if step.Deploys > 0 {
		step.DeploySuccessRate = float64(step.DeploySucceeded) / float64(step.Deploys)
	}
	step.TimeToActive, step.Build, step.Release = Summarize(toActive), Summarize(builds), Summarize(releases)
	r.mu.Lock()
	step.Tenants, step.Running = len(r.tenants), len(r.urls)
	urls := append([]string(nil), r.urls...)
	running := append([]RunningApp(nil), r.running...)
	r.mu.Unlock()
	if err != nil {
		step.Aborted = r.abortReason(ctx, err)
		return r.finishStep(step, began), wave
	}
	if ctx.Err() != nil {
		step.Aborted = r.abortReason(ctx, ctx.Err())
		return r.finishStep(step, began), wave
	}

	rps := min(r.cfg.Load.RPSPerApp*float64(len(urls)), r.cfg.Load.MaxTotalRPS)
	r.deps.Log("step of %d apps: %d serve; %.0f requests a second for %s", target, len(urls), rps, r.cfg.Load.Duration)
	loadStarted := r.deps.Clock()
	step.Edge = r.deps.Load.Drive(ctx, urls, rps, r.cfg.Load.Duration)
	// The load runs from its first request to its last answer, as Drive measured it; the time
	// Drive then spends on its summary is not load.
	load := LoadWindow{End: r.deps.Clock(), Duration: r.deps.Clock().Sub(loadStarted)}
	if step.Edge.Duration > 0 {
		load = LoadWindow{End: loadStarted.Add(step.Edge.Duration), Duration: step.Edge.Duration}
	}
	if ctx.Err() != nil {
		step.Aborted = r.abortReason(ctx, ctx.Err())
		return r.finishStep(step, began), wave
	}
	if dp, ok := r.deps.Sampler.(DeployPathSampler); ok {
		step.DeployPath = dp.DeployPath(ctx, r.deps.Clock().Sub(began))
	}
	if s, err := r.sample(ctx); err == nil {
		step.Clusters, step.Nodes = s.Clusters, s.Nodes()
		if reason := r.overCaps(s); reason != "" {
			step.Aborted = reason
		}
	} else {
		r.deps.Log("the clusters could not be read after the load: %v", err)
	}
	r.placement(ctx, &step)
	r.placementRules(ctx, &step)
	r.footprint(ctx, &step, load, running)
	step.Breaches = EvaluateSLOs(step, r.cfg.SLOs)
	step.WithinSLO = len(step.Breaches) == 0 && step.Aborted == ""
	step.Saturation = FindSaturation(step, r.baseline, r.cfg.SaturationThreshold)
	if step.Saturation != nil && step.Saturation.Resource == "edge errors" && step.Edge.Statuses[429] > step.Edge.Errors/2 {
		step.Saturation.Resource = "edge rate limit (HTTP 429)"
	}
	return r.finishStep(step, began), wave
}

// placement records where the run's tenants run after the step, when the sampler can tell,
// and whether their cells are balanced. A store that cannot answer leaves the step without
// cells and says so in the log.
func (r *run) placement(ctx context.Context, step *StepResult) {
	ps, ok := r.deps.Sampler.(PlacementSampler)
	if !ok || step.Clusters == nil {
		return
	}
	pods, err := ps.TenantPods(ctx)
	if err != nil {
		r.deps.Log("the tenants' cells could not be read after the step: %v", err)
		return
	}
	r.mu.Lock()
	tenants := append([]Tenant(nil), r.tenants...)
	r.mu.Unlock()
	step.Cells = CellPlacements(tenants, pods, step.Clusters)
	var baseline []ClusterSample
	if r.baseline != nil {
		baseline = r.baseline.Clusters
	}
	step.Imbalance = PlacementImbalance(step.Cells, baseline)
}

// footprint records the CPU and memory of the run's app pods over the step's load, every query
// evaluated at its end, when the sampler can read them. A store that cannot answer is the
// step's footprint error.
func (r *run) footprint(ctx context.Context, step *StepResult, load LoadWindow, running []RunningApp) {
	fs, ok := r.deps.Sampler.(FootprintSampler)
	if !ok {
		return
	}
	pods, err := fs.AppContainers(ctx, load)
	if err != nil {
		step.Footprint = &StepFootprint{Window: load, Error: err.Error(), NotProof: []string{"the containers could not be read"}}
		return
	}
	f := Footprint(pods, FootprintExpectation{Apps: running, Cells: r.cfg.CellNames, Window: load})
	step.Footprint = &f
}

// placementRules keeps the placement decisions the step made, by rule, when the sampler
// can read them before and after it.
func (r *run) placementRules(ctx context.Context, step *StepResult) {
	before := r.rules
	r.rules = r.readPlacementRules(ctx)
	if before == nil || r.rules == nil {
		return
	}
	if step.PlacementRules = placementRuleDelta(before, r.rules); step.PlacementRules == nil {
		r.deps.Log("a placement decision counter went down during the step (an API replica restarted): the step keeps no decisions")
	}
}

func (r *run) readPlacementRules(ctx context.Context) map[string]float64 {
	ps, ok := r.deps.Sampler.(PlacementRuleSampler)
	if !ok {
		return nil
	}
	rules, err := ps.PlacementRules(ctx)
	if err != nil {
		r.deps.Log("the placement decisions could not be read: %v", err)
		return nil
	}
	return rules
}

func (r *run) finishStep(step StepResult, began time.Time) StepResult {
	step.Duration = r.deps.Clock().Sub(began)
	step.CumulativeCostUSD = r.meter.Spent()
	if step.Clusters == nil {
		r.mu.Lock()
		step.Clusters, step.Nodes = r.lastSamp.Clusters, r.lastSamp.Nodes()
		r.mu.Unlock()
	}
	r.deps.Log("step of %d apps: %d of %d deploys ACTIVE, edge p95 %s, error rate %.4f, breaches %v",
		step.Apps, step.DeploySucceeded, step.Deploys, step.Edge.Latency.P95, step.Edge.ErrorRate, step.Breaches)
	return step
}

func (r *run) abortReason(ctx context.Context, err error) string {
	if reason := r.stopReason(); reason != "" {
		return reason
	}
	if ctx.Err() != nil {
		return StopInterrupted
	}
	return fmt.Sprintf("%s: %v", StopSetupFailed, err)
}

// deployRange deploys the apps numbered first to target-1, signing tenants up as they are
// needed. At most DeployConcurrency deploys run at once, and at most TenantConcurrency of
// one tenant. A tenant that cannot be signed up stops the step.
func (r *run) deployRange(ctx context.Context, first, target int) ([]DeployResult, error) {
	type job struct {
		tenant  Tenant
		project string
	}
	var jobs []job
	for i := first; i < target; i++ {
		tenant, err := r.tenantFor(ctx, i/r.cfg.AppsPerTenant)
		if err != nil {
			return nil, fmt.Errorf("sign up tenant %d: %w", i/r.cfg.AppsPerTenant, err)
		}
		project := ProjectName(i)
		// In the ledger before the first request, so a deploy cut short is still deleted.
		if err := r.record(func(l *Ledger) {
			l.Projects = append(l.Projects, LedgerProject{Tenant: tenant.Index, Project: project})
		}); err != nil {
			return nil, err
		}
		jobs = append(jobs, job{tenant, project})
	}

	results := make([]DeployResult, len(jobs))
	all := make(chan struct{}, r.cfg.DeployConcurrency)
	perTenant := map[int]chan struct{}{}
	for _, j := range jobs {
		if perTenant[j.tenant.Index] == nil {
			perTenant[j.tenant.Index] = make(chan struct{}, r.cfg.TenantConcurrency)
		}
	}
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mine := perTenant[j.tenant.Index]
			select {
			case mine <- struct{}{}:
			case <-ctx.Done():
				results[i] = DeployResult{Phase: "queue", Error: ctx.Err().Error()}
				return
			}
			defer func() { <-mine }()
			select {
			case all <- struct{}{}:
			case <-ctx.Done():
				results[i] = DeployResult{Phase: "queue", Error: ctx.Err().Error()}
				return
			}
			defer func() { <-all }()
			res := r.deps.Deployer.Deploy(ctx, j.tenant, j.project)
			if res.OK {
				r.mu.Lock()
				r.urls = append(r.urls, res.URL)
				r.running = append(r.running, RunningApp{TenantID: j.tenant.TenantID, Project: j.project})
				r.mu.Unlock()
			}
			results[i] = res
		}()
	}
	wg.Wait()
	return results, nil
}

// tenantFor returns the run's tenant number index, signing it up first when it is new.
func (r *run) tenantFor(ctx context.Context, index int) (Tenant, error) {
	r.mu.Lock()
	if index < len(r.tenants) {
		t := r.tenants[index]
		r.mu.Unlock()
		return t, nil
	}
	r.mu.Unlock()
	t, err := r.deps.Tenants.Create(ctx, index)
	if t.TenantID != "" || t.IdentityID != "" {
		// Even half made, it is recorded, so the clean-up deletes what exists of it.
		r.mu.Lock()
		r.tenants = append(r.tenants, t)
		r.mu.Unlock()
		if recErr := r.record(func(l *Ledger) { l.Tenants = append(l.Tenants, t) }); recErr != nil && err == nil {
			err = recErr
		}
	}
	return t, err
}

// record changes the ledger and writes it whole, through a temporary file, mode 0600.
func (r *run) record(change func(*Ledger)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(&r.ledger)
	if r.deps.LedgerPath == "" {
		return nil
	}
	raw, err := json.MarshalIndent(r.ledger, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.deps.LedgerPath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(r.deps.LedgerPath), 0o700); err != nil {
		return fmt.Errorf("the ledger's directory: %w", err)
	}
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write the ledger: %w", err)
	}
	return os.Rename(tmp, r.deps.LedgerPath)
}

// cleanup deletes every project of the ledger, then every tenant, with a context of its
// own: the run's may be spent. What it could not delete is named.
func (r *run) cleanup() CleanupResult {
	ctx, cancel := context.WithTimeout(context.Background(), r.cfg.Caps.CleanupBudget)
	defer cancel()
	r.mu.Lock()
	projects := append([]LedgerProject(nil), r.ledger.Projects...)
	tenants := append([]Tenant(nil), r.tenants...)
	r.mu.Unlock()
	byIndex := map[int]Tenant{}
	for _, t := range tenants {
		byIndex[t.Index] = t
	}

	var (
		mu     sync.Mutex
		result CleanupResult
		wg     sync.WaitGroup
		slots  = make(chan struct{}, max(r.cfg.DeployConcurrency, 1))
	)
	left := func(format string, args ...any) {
		mu.Lock()
		result.Left = append(result.Left, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	for _, p := range projects {
		t, ok := byIndex[p.Tenant]
		if !ok {
			left("project %s of tenant %d, whose tenant was never made", p.Project, p.Tenant)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			if err := r.deps.Deployer.DeleteProject(ctx, t, p.Project); err != nil {
				left("project %s of tenant %s: %v", p.Project, t.TenantID, err)
				return
			}
			mu.Lock()
			result.ProjectsDeleted++
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, t := range tenants {
		if err := r.deps.Tenants.Delete(ctx, t); err != nil {
			left("tenant %s (%s, identity %s): %v", t.TenantID, t.Email, t.IdentityID, err)
			continue
		}
		result.TenantsDeleted++
	}
	result.Complete = len(result.Left) == 0
	if errors.Is(ctx.Err(), context.DeadlineExceeded) && result.Complete {
		result.Complete = false
		result.Left = append(result.Left, "the clean-up ran out of its time")
	}
	return result
}
