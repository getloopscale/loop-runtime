// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// The capacity run against a deployed environment. infra/preprod/capacity.sh starts it on
// preprod with what it needs:
//
//	LOOP_RUNTIME_DOGFOOD_CLOUD_URL, _APP_URL, _AUTH_URL, _DEEP_HEALTH_URL  the public addresses
//	LOOP_RUNTIME_DOGFOOD_KRATOS_ADMIN_URL   Kratos's admin API, to delete the identities it made
//	LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT       the cluster of the console, to grant early access
//	LOOP_RUNTIME_CAPACITY_CLUSTERS          the kubectl contexts it reads, separated by spaces
//	LOOP_RUNTIME_CAPACITY_SQL_POD           the pod on core that reaches the platform's database
//	LOOP_RUNTIME_CAPACITY_METRICS_URL       the metrics store; empty reads the clusters' APIs only
//	LOOP_RUNTIME_CAPACITY_OUT               where capacity.json, summary.md and ledger.json go
//	LOOP_RUNTIME_CAPACITY_RUN_ID            tells this run's tenants from another's
//	LOOP_RUNTIME_CAPACITY_COMMIT            the full SHA of the installed commit, kept in the results
//
// and the parameters of config.go. It passes when it measured at least one step and deleted
// everything it created: a step that breaches an objective is the answer it looks for, not a
// failure.
package platformcapacity

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/dogfood"
)

func required(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("set %s", name)
	}
	return value
}

func TestPlatformCapacityLive(t *testing.T) {
	cfg, err := ConfigFromEnv(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	out := required(t, "LOOP_RUNTIME_CAPACITY_OUT")
	runID := required(t, "LOOP_RUNTIME_CAPACITY_RUN_ID")
	kratos := required(t, dogfood.KratosAdminEnv)
	required(t, dogfood.CoreContextEnv)
	clusters := strings.Fields(required(t, "LOOP_RUNTIME_CAPACITY_CLUSTERS"))
	sqlPod := required(t, "LOOP_RUNTIME_CAPACITY_SQL_POD")
	if cfg.Commit == "" {
		t.Fatal("set LOOP_RUNTIME_CAPACITY_COMMIT to the full SHA of the installed commit: the results name it")
	}
	cfg.CellNames = cellNames(clusters)
	if cells := cellContexts(clusters); cfg.StepsPerCell != nil && cfg.Cells != cells {
		t.Fatalf("LOOP_RUNTIME_CAPACITY_CELLS is %d, and LOOP_RUNTIME_CAPACITY_CLUSTERS names %d cells", cfg.Cells, cells)
	}

	// SIGTERM from the job's time limit ends the ramp; the clean-up still runs.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	env := dogfood.DefaultEnv()
	if err := dogfood.HealthcheckCloud(ctx, env); err != nil {
		t.Fatalf("deep health before the run: %v", err)
	}

	var metrics *MetricsStore
	if u := os.Getenv("LOOP_RUNTIME_CAPACITY_METRICS_URL"); u != "" {
		metrics = &MetricsStore{URL: u, Client: &http.Client{Timeout: 30 * time.Second}, ClusterLabel: "cluster"}
	}
	setter := SQLPlanSetter{Context: os.Getenv(dogfood.CoreContextEnv), Namespace: "loop-runtime-system", Pod: sqlPod}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 64
	deps := Deps{
		Tenants:  LiveTenants{Env: env, RunID: runID, Plan: cfg.Plan, SetPlan: setter.Set, KratosAdminURL: kratos},
		Deployer: NewLiveDeployer(env),
		Sampler:  ClusterSampler{Contexts: clusters, Kubectl: dogfood.HostKubectl, Metrics: metrics},
		Load: HTTPLoad{Client: &http.Client{Timeout: 10 * time.Second, Transport: transport},
			Path: cfg.Load.Path, MaxInFlight: cfg.Load.MaxInFlight},
		LedgerPath: filepath.Join(out, "ledger.json"),
		Log:        t.Logf,
	}
	report := Run(ctx, cfg, deps)
	if err := WriteReport(out, report); err != nil {
		t.Errorf("the report: %v", err)
	}
	t.Log("\n" + RenderSummary(report))

	if !report.Cleanup.Complete {
		t.Errorf("the clean-up left: %s", strings.Join(report.Cleanup.Left, "; "))
	}
	switch {
	case len(report.Steps) == 0:
		t.Errorf("no step was measured: %s", report.StopReason)
	case strings.HasPrefix(report.StopReason, StopSetupFailed), report.StopReason == StopInterrupted:
		t.Errorf("the run did not end on its own: %s", report.StopReason)
	case strings.HasPrefix(report.StopReason, StopPlacementImbalance):
		// The run measured one cell, not the platform (getloopscale/loop-runtime#980).
		t.Errorf("%s", report.StopReason)
	}
}
