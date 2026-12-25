// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package platformcapacity measures how many apps an environment of the platform holds:
// it adds tenants and apps in steps, each app a real deploy through the public API (a
// source upload, its build, its release ACTIVE and its public URL answering 200), puts a
// sustained HTTP load on every app that runs, and stops at the first step that breaches
// an objective or a safety cap. Everything it creates is deleted at the end, also when the
// run fails or is stopped.
//
// The pure parts (configuration, statistics, objectives, saturation, cost, the ramp)
// are covered by the hermetic tests of this package. live.go binds them to an
// environment, and capacity_live_test.go (build tag live) runs them; infra/preprod/capacity.sh
// is the entry point on preprod.
package platformcapacity

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The ceilings no parameter may pass. They bound what a mistyped input can cost.
const (
	maxStepApps       = 500
	maxCostUSDCeiling = 200
	// The runner machine terminates after 180 minutes (infra-modules compute/ci-runner,
	// max_lifetime_minutes), and the run needs time to set up and to clean up after the ramp.
	maxDurationCeiling = 140 * time.Minute
	maxNodesCeiling    = 200
	maxRPSCeiling      = 2000
	maxCells           = 10
)

// ProofStepsPerCell are the steps of the phase 10 proof of the cell operator, in apps per cell;
// LOOP_RUNTIME_CAPACITY_STEPS_PER_CELL=proof selects them.
var ProofStepsPerCell = []int{50, 80, 110, 140, 160}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// SLOs are the objectives a step must meet for its app count to count as supported.
type SLOs struct {
	MinDeploySuccessRate float64       `json:"min_deploy_success_rate"`
	MaxTimeToActiveP95   time.Duration `json:"max_time_to_active_p95"`
	MaxEdgeP95           time.Duration `json:"max_edge_p95"`
	MaxEdgeP99           time.Duration `json:"max_edge_p99"`
	MaxEdgeErrorRate     float64       `json:"max_edge_error_rate"`
}

// DefaultSLOs are the objectives of a run that names none.
func DefaultSLOs() SLOs {
	return SLOs{
		MinDeploySuccessRate: 0.95,
		MaxTimeToActiveP95:   15 * time.Minute,
		MaxEdgeP95:           800 * time.Millisecond,
		MaxEdgeP99:           2 * time.Second,
		MaxEdgeErrorRate:     0.01,
	}
}

// Caps stop the ramp before it costs more than it should. A cap that stops the run is a
// stop reason, not a breach: the platform may hold more.
type Caps struct {
	// MaxDuration bounds the ramp and its load. The clean-up has CleanupBudget after it.
	MaxDuration   time.Duration `json:"max_duration"`
	CleanupBudget time.Duration `json:"cleanup_budget"`
	// MaxCostUSD bounds the estimated cost of the environment's machines and control
	// planes while the run lasts (cost.go).
	MaxCostUSD float64 `json:"max_cost_usd"`
	// MaxNodes bounds the nodes of all the clusters together.
	MaxNodes int `json:"max_nodes"`
}

// Load is the sustained HTTP load of each step, spread evenly over every app that runs.
type Load struct {
	RPSPerApp   float64       `json:"rps_per_app"`
	MaxTotalRPS float64       `json:"max_total_rps"`
	Duration    time.Duration `json:"duration"`
	MaxInFlight int           `json:"max_in_flight"`
	Path        string        `json:"path"`
}

// Config is one run.
type Config struct {
	// Steps are the app counts the ramp reaches, increasing. Each step adds apps to those
	// of the steps before it.
	Steps []int `json:"steps"`
	// StepsPerCell, when set, are the steps as apps per cell, and Steps is each times Cells.
	StepsPerCell []int `json:"steps_per_cell,omitempty"`
	Cells        int   `json:"cells,omitempty"`
	// CellNames are the cells of the run, from its kubectl contexts: a step's footprint must
	// cover each of them and no other.
	CellNames []string `json:"cell_names,omitempty"`
	// Commit is the full SHA of the installed commit (LOOP_RUNTIME_CAPACITY_COMMIT).
	Commit string `json:"commit"`
	// AppsPerTenant is how many apps, one project each, a tenant holds before the ramp
	// signs up the next. It must fit the plan's project cap (Plan).
	AppsPerTenant int `json:"apps_per_tenant"`
	// Plan is the plan every tenant of the run is put on.
	Plan string `json:"plan"`
	// DeployConcurrency is how many deploys run at once.
	DeployConcurrency int `json:"deploy_concurrency"`
	// TenantConcurrency is how many deploys of one tenant run at once. The API runs 3
	// builds of a tenant at once and reaps a build queued for 5 minutes, so more would
	// measure the harness's own queue.
	TenantConcurrency int  `json:"tenant_concurrency"`
	SLOs              SLOs `json:"slos"`
	Caps              Caps `json:"caps"`
	Load              Load `json:"load"`
	// SaturationThreshold is the share of a cluster's allocatable CPU, memory or pod slots
	// past which the resource counts as saturated.
	SaturationThreshold float64 `json:"saturation_threshold"`
	// Prices are on-demand US$ per hour by instance type; DefaultNodeUSDPerHour prices a type
	// with none, and ControlPlaneUSDPerHour each cluster's EKS control plane.
	Prices                 map[string]float64 `json:"prices"`
	DefaultNodeUSDPerHour  float64            `json:"default_node_usd_per_hour"`
	ControlPlaneUSDPerHour float64            `json:"control_plane_usd_per_hour"`
	// SampleInterval is how often the clusters are read for the cost and the node cap.
	SampleInterval time.Duration `json:"sample_interval"`
	// DeployTimeout bounds one deploy from its upload to its URL answering 200.
	DeployTimeout time.Duration `json:"deploy_timeout"`
}

// DefaultPrices are on-demand Linux prices in us-east-1, US$ per hour, of the instance
// types preprod's node groups use (AWS Price List API, read on 2026-12-19). A type that
// is missing is priced at DefaultNodeUSDPerHour and named in the report.
func DefaultPrices() map[string]float64 {
	return map[string]float64{
		"t3.medium": 0.0416, "t3.large": 0.0832, "t3.xlarge": 0.1664, "t3a.large": 0.0752,
		"m5.large": 0.096, "m6i.large": 0.096, "m6a.large": 0.0864, "m7i.large": 0.1008,
		"m8i.2xlarge": 0.42336, "m8i-flex.2xlarge": 0.4022, "c8i.2xlarge": 0.37484, "c8i-flex.2xlarge": 0.35608,
	}
}

// planProjects is the project cap of each plan, nil for none: the projects metric of
// plan_limits (api/internal/db/migrations/000002 and 000032). Each app of the run is a
// project of its own, so a tenant holds at most this many.
var planProjects = map[string]*int{"starter": ptr(1), "pro": ptr(10), "team": ptr(10), "enterprise": nil}

func ptr[T any](v T) *T { return &v }

// ConfigFromEnv reads a run from LOOP_RUNTIME_CAPACITY_* variables; each one unset keeps
// its default.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{
		Steps:             []int{10, 25, 50, 100, 200},
		AppsPerTenant:     5,
		Plan:              "pro",
		DeployConcurrency: 10,
		TenantConcurrency: 3,
		SLOs:              DefaultSLOs(),
		Caps: Caps{
			MaxDuration:   120 * time.Minute,
			CleanupBudget: 25 * time.Minute,
			MaxCostUSD:    15,
			MaxNodes:      60,
		},
		Load: Load{
			RPSPerApp:   2,
			MaxTotalRPS: 400,
			Duration:    5 * time.Minute,
			MaxInFlight: 512,
			Path:        "/health",
		},
		SaturationThreshold:    0.85,
		Prices:                 DefaultPrices(),
		DefaultNodeUSDPerHour:  0.40,
		ControlPlaneUSDPerHour: 0.10,
		SampleInterval:         time.Minute,
		DeployTimeout:          30 * time.Minute,
	}
	r := envReader{getenv: getenv}
	if raw := r.raw("STEPS"); raw != nil {
		cfg.Steps = r.steps("STEPS", *raw, maxStepApps)
	}
	if raw := r.raw("STEPS_PER_CELL"); raw != nil {
		r.integer("CELLS", &cfg.Cells, 1, maxCells)
		switch {
		case r.raw("STEPS") != nil:
			r.fail("STEPS_PER_CELL", "set it or LOOP_RUNTIME_CAPACITY_STEPS, not both")
		case cfg.Cells == 0:
			r.fail("STEPS_PER_CELL", "the steps per cell need LOOP_RUNTIME_CAPACITY_CELLS, the number of cells")
		default:
			if strings.TrimSpace(*raw) == "proof" {
				cfg.StepsPerCell = slices.Clone(ProofStepsPerCell)
			} else {
				cfg.StepsPerCell = r.steps("STEPS_PER_CELL", *raw, maxStepApps/cfg.Cells)
			}
			if len(cfg.StepsPerCell) == 0 {
				break
			}
			if cfg.StepsPerCell[len(cfg.StepsPerCell)-1]*cfg.Cells > maxStepApps {
				r.fail("STEPS_PER_CELL", "%d apps on each of %d cells pass the ceiling of %d apps", cfg.StepsPerCell[len(cfg.StepsPerCell)-1], cfg.Cells, maxStepApps)
				break
			}
			cfg.Steps = make([]int, len(cfg.StepsPerCell))
			for i, n := range cfg.StepsPerCell {
				cfg.Steps[i] = n * cfg.Cells
			}
		}
	}
	if raw := r.raw("COMMIT"); raw != nil {
		cfg.Commit = strings.TrimSpace(*raw)
		if !fullSHA.MatchString(cfg.Commit) {
			r.fail("COMMIT", "%q is not the full SHA of a commit", *raw)
		}
	}
	r.integer("APPS_PER_TENANT", &cfg.AppsPerTenant, 1, 100)
	if raw := r.raw("PLAN"); raw != nil {
		cfg.Plan = strings.TrimSpace(*raw)
	}
	r.integer("DEPLOY_CONCURRENCY", &cfg.DeployConcurrency, 1, 50)
	r.integer("TENANT_CONCURRENCY", &cfg.TenantConcurrency, 1, 10)
	r.fraction("SLO_DEPLOY_SUCCESS", &cfg.SLOs.MinDeploySuccessRate)
	r.duration("SLO_ACTIVE_P95", &cfg.SLOs.MaxTimeToActiveP95, time.Hour)
	r.duration("SLO_EDGE_P95", &cfg.SLOs.MaxEdgeP95, time.Minute)
	r.duration("SLO_EDGE_P99", &cfg.SLOs.MaxEdgeP99, time.Minute)
	r.fraction("SLO_EDGE_ERRORS", &cfg.SLOs.MaxEdgeErrorRate)
	r.minutes("MAX_MINUTES", &cfg.Caps.MaxDuration, maxDurationCeiling)
	r.number("MAX_USD", &cfg.Caps.MaxCostUSD, maxCostUSDCeiling)
	r.integer("MAX_NODES", &cfg.Caps.MaxNodes, 1, maxNodesCeiling)
	r.number("RPS_PER_APP", &cfg.Load.RPSPerApp, 100)
	r.number("MAX_RPS", &cfg.Load.MaxTotalRPS, maxRPSCeiling)
	r.duration("LOAD_DURATION", &cfg.Load.Duration, 30*time.Minute)
	r.fraction("SATURATION", &cfg.SaturationThreshold)
	if raw := r.raw("PRICES"); raw != nil {
		r.prices(*raw, cfg.Prices)
	}
	if r.err != nil {
		return Config{}, r.err
	}
	limit, known := planProjects[cfg.Plan]
	switch {
	case !known:
		return Config{}, fmt.Errorf("LOOP_RUNTIME_CAPACITY_PLAN: %q is not starter, pro, team or enterprise", cfg.Plan)
	case limit != nil && cfg.AppsPerTenant > *limit:
		return Config{}, fmt.Errorf("LOOP_RUNTIME_CAPACITY_APPS_PER_TENANT: %d apps, one project each, do not fit the %s plan's %d projects",
			cfg.AppsPerTenant, cfg.Plan, *limit)
	}
	return cfg, nil
}

// envReader keeps the first error, so a configuration names its first wrong variable.
type envReader struct {
	getenv func(string) string
	err    error
}

func (r *envReader) fail(name, format string, args ...any) {
	if r.err == nil {
		r.err = fmt.Errorf("LOOP_RUNTIME_CAPACITY_%s: %s", name, fmt.Sprintf(format, args...))
	}
}

// raw is the variable's value, or nil when it is unset or empty.
func (r *envReader) raw(name string) *string {
	value := r.getenv("LOOP_RUNTIME_CAPACITY_" + name)
	if value == "" {
		return nil
	}
	return &value
}

func (r *envReader) steps(name, raw string, ceiling int) []int {
	var steps []int
	for _, field := range strings.Split(raw, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		n, err := strconv.Atoi(field)
		if err != nil || n < 1 || n > ceiling {
			r.fail(name, "%q is not an app count from 1 to %d", field, ceiling)
			return nil
		}
		if len(steps) > 0 && n <= steps[len(steps)-1] {
			r.fail(name, "the steps must increase: %d comes after %d", n, steps[len(steps)-1])
			return nil
		}
		steps = append(steps, n)
	}
	if len(steps) == 0 {
		r.fail(name, "no step in %q", raw)
	}
	return steps
}

func (r *envReader) integer(name string, into *int, minimum, maximum int) {
	raw := r.raw(name)
	if raw == nil {
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(*raw))
	if err != nil || n < minimum || n > maximum {
		r.fail(name, "%q is not a whole number from %d to %d", *raw, minimum, maximum)
		return
	}
	*into = n
}

// number reads a positive number no larger than ceiling.
func (r *envReader) number(name string, into *float64, ceiling float64) {
	raw := r.raw(name)
	if raw == nil {
		return
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(*raw), 64)
	if err != nil || n <= 0 || n > ceiling {
		r.fail(name, "%q is not a number above 0 and up to %g", *raw, ceiling)
		return
	}
	*into = n
}

// fraction reads a number above 0 and up to 1.
func (r *envReader) fraction(name string, into *float64) { r.number(name, into, 1) }

func (r *envReader) duration(name string, into *time.Duration, ceiling time.Duration) {
	raw := r.raw(name)
	if raw == nil {
		return
	}
	d, err := time.ParseDuration(strings.TrimSpace(*raw))
	if err != nil || d <= 0 || d > ceiling {
		r.fail(name, "%q is not a duration above 0 and up to %s (like 300ms or 15m)", *raw, ceiling)
		return
	}
	*into = d
}

func (r *envReader) minutes(name string, into *time.Duration, ceiling time.Duration) {
	raw := r.raw(name)
	if raw == nil {
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(*raw))
	if err != nil || n < 1 || time.Duration(n)*time.Minute > ceiling {
		r.fail(name, "%q is not a number of minutes from 1 to %.0f", *raw, ceiling.Minutes())
		return
	}
	*into = time.Duration(n) * time.Minute
}

// prices reads "type=US$ per hour" pairs separated by commas into prices.
func (r *envReader) prices(raw string, prices map[string]float64) {
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, value, ok := strings.Cut(pair, "=")
		price, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if !ok || strings.TrimSpace(name) == "" || err != nil || price <= 0 || price > 100 {
			r.fail("PRICES", "%q is not <instance type>=<US$ per hour>", pair)
			return
		}
		prices[strings.TrimSpace(name)] = price
	}
}
