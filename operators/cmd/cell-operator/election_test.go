// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// electionGateway is a cell gateway that hands out no command and version 0 for every
// environment, and records each request for versions: the first step of every report.
type electionGateway struct {
	mu sync.Mutex
	// versions counts the requests for versions; early counts those made before the
	// other agent was stopped.
	versions int
	early    int
	stopped  func() bool
	notify   chan struct{}
}

func newElectionGateway(stopped func() bool) *electionGateway {
	return &electionGateway{stopped: stopped, notify: make(chan struct{})}
}

func (g *electionGateway) Claim(context.Context, int32) ([]cellapi.Command, error) { return nil, nil }
func (g *electionGateway) Acknowledge(context.Context, string, cellapi.Acknowledgement) error {
	return nil
}
func (g *electionGateway) Defer(context.Context, string, cellapi.Deferral) error { return nil }
func (g *electionGateway) Fail(context.Context, string, cellapi.Failure) error   { return nil }
func (g *electionGateway) ReportStatus(context.Context, cellapi.Status) (bool, error) {
	return false, nil
}

func (g *electionGateway) StatusVersions(_ context.Context, uids []string) ([]int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.versions++
	if !g.stopped() {
		g.early++
	}
	close(g.notify)
	g.notify = make(chan struct{})
	return make([]int64, len(uids)), nil
}

// await returns once the gateway got n requests for versions.
func (g *electionGateway) await(t *testing.T, n int, what string) {
	t.Helper()
	guard := time.NewTimer(time.Minute)
	defer guard.Stop()
	for {
		g.mu.Lock()
		got, ch := g.versions, g.notify
		g.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-ch:
		case <-guard.C:
			t.Fatalf("%s: %d requests for versions after a minute, want %d", what, got, n)
		}
	}
}

func (g *electionGateway) counts() (versions, early int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.versions, g.early
}

// H2 of formal/delivery StatusVersion.tla, on the manager the binary builds: of two agents
// of a cell on one lease, only the elected one reports; the other starts reporting only
// once the first one stopped, and its reports begin by asking for the versions.
func TestOnlyTheElectedAgentReports(t *testing.T) {
	cell := celltest.Start(t)
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "election-env"}}
	if err := cell.Admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	// One registration, so every report asks for its version.
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "election-env", Namespace: celltest.PlatformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: loopruntimev1.EnvironmentIdentity{
				TenantUID: "0a000000-0000-4000-8000-000000000001", ProjectUID: "0b000000-0000-4000-8000-000000000001",
				EnvironmentUID: "0c000000-0000-4000-8000-000000000001",
			},
			CellID: "cell-0", Epoch: 1,
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}},
			ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-pro"},
			Limits: loopruntimev1.EnvironmentLimits{
				MaxReplicas: 5, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"),
				ContainerEphemeralStorage: resource.MustParse("1Gi"),
			},
		},
	}
	if err := cell.Admin.Create(ctx, reg); err != nil {
		t.Fatal(err)
	}

	cfg := config{
		controller: ControllerDeliveryAgent, cellID: "cell-0", platformNamespace: celltest.PlatformNamespace,
		batch: 1, pollInterval: 50 * time.Millisecond, maxBackoff: time.Second, statusInterval: 50 * time.Millisecond,
		replyAttempts: 1, requestTimeout: 10 * time.Second, healthProbeAddr: "0", metricsAddr: "0",
	}
	// start runs one agent's manager as the binary builds it, as the agent's
	// ServiceAccount. Only the lease's timings are shortened, so the test does not wait
	// the production lease out.
	start := func(g *electionGateway) (stop func()) {
		opts := managerOptions(cfg, cell.Scheme)
		lease, renew, retry := 4*time.Second, 2*time.Second, 200*time.Millisecond
		opts.LeaseDuration, opts.RenewDeadline, opts.RetryPeriod = &lease, &renew, &retry
		mgr, err := ctrl.NewManager(cell.ConfigAs(celltest.ServiceAccount(celltest.AgentSA)), opts)
		if err != nil {
			t.Fatal(err)
		}
		if err := addDelivery(mgr, cfg, g); err != nil {
			t.Fatal(err)
		}
		mctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(mctx) }()
		return func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("manager stopped with %v", err)
			}
		}
	}

	var mu sync.Mutex
	firstStopped := false
	never := func() bool { return true }
	first := newElectionGateway(never)
	stopFirst := start(first)
	first.await(t, 1, "the first agent")

	second := newElectionGateway(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstStopped
	})
	stopSecond := start(second)
	defer stopSecond()
	// The second agent contends for the lease while the first one renews it and keeps
	// reporting: forty more reports span ten of the second one's attempts at least.
	v, _ := first.counts()
	first.await(t, v+40, "the first agent, elected")
	mu.Lock()
	firstStopped = true
	mu.Unlock()
	stopFirst()
	second.await(t, 1, "the second agent, after the first one stopped")
	if _, early := second.counts(); early != 0 {
		t.Fatalf("the second agent asked for versions %d times while the first one held the lease", early)
	}
}
