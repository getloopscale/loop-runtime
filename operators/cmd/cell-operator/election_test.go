// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"net/http"
	"strings"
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
func (g *electionGateway) Observe(context.Context, cellapi.Observation) (string, error) {
	return cellapi.OutcomeTaken, nil
}
func (g *electionGateway) ReportStatus(context.Context, cellapi.Status) (bool, error) {
	return false, nil
}

func (g *electionGateway) StatusVersions(_ context.Context, uids []string, _ []cellapi.CandidateRef) ([]int64, []cellapi.CandidateOutcome, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.versions++
	if !g.stopped() {
		g.early++
	}
	close(g.notify)
	g.notify = make(chan struct{})
	return make([]int64, len(uids)), noOutcomes(len(uids)), nil
}

// noOutcomes is the gateway's answer for candidates it knows nothing of.
func noOutcomes(n int) []cellapi.CandidateOutcome {
	out := make([]cellapi.CandidateOutcome, n)
	for i := range out {
		out[i].Outcome = cellapi.CandidateNone
	}
	return out
}

// leaseReads counts the requests a manager makes for the cell's lease.
type leaseReads struct {
	mu     sync.Mutex
	n      int
	notify chan struct{}
}

func newLeaseReads() *leaseReads { return &leaseReads{notify: make(chan struct{})} }

func (l *leaseReads) wrap(rt http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/leases/"+LeaseName) {
			l.mu.Lock()
			l.n++
			close(l.notify)
			l.notify = make(chan struct{})
			l.mu.Unlock()
		}
		return rt.RoundTrip(r)
	})
}

// await returns once the manager read the lease n times.
func (l *leaseReads) await(t *testing.T, n int) {
	t.Helper()
	guard := time.NewTimer(time.Minute)
	defer guard.Stop()
	for {
		l.mu.Lock()
		got, ch := l.n, l.notify
		l.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-ch:
		case <-guard.C:
			t.Fatalf("the second agent read the lease %d times in a minute, want %d", got, n)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
	registry := cell.As(t, celltest.ServiceAccount(celltest.RegistrySA))
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "election-env"}}
	if err := cell.Admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	// One registration, so every report asks for its version.
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "election-env", Namespace: celltest.PlatformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: loopruntimev1.EnvironmentIdentity{
				TenantID: "tn-election", ProjectID: "election",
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
	if err := registry.Create(ctx, reg); err != nil {
		t.Fatal(err)
	}

	cfg := config{
		controller: ControllerDeliveryAgent, cellID: "cell-0", platformNamespace: celltest.PlatformNamespace,
		batch: 1, pollInterval: 50 * time.Millisecond, maxBackoff: time.Second, statusInterval: 50 * time.Millisecond,
		replyAttempts: 1, requestTimeout: 10 * time.Second, healthProbeAddr: "0", metricsAddr: "0",
	}
	// start runs one agent's manager as the binary builds it, lease timings included, as
	// the agent's ServiceAccount. The first manager gives the lease up when it stops, so
	// the second need not wait it out.
	start := func(g *electionGateway, lease *leaseReads) (stop func()) {
		opts := managerOptions(cfg, cell.Scheme)
		restCfg := cell.ConfigAs(celltest.ServiceAccount(celltest.AgentSA))
		if lease != nil {
			restCfg.Wrap(lease.wrap)
		}
		mgr, err := ctrl.NewManager(restCfg, opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := addDelivery(mgr, cfg, g); err != nil {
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
	stopFirst := start(first, nil)
	first.await(t, 1, "the first agent")

	second := newElectionGateway(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstStopped
	})
	lease := newLeaseReads()
	stopSecond := start(second, lease)
	defer stopSecond()
	// The second agent contends for the lease while the first one holds it and keeps
	// reporting: the first is stopped only after the second read the lease twice, so it
	// tried and failed to take it at least once, and asked for no version meanwhile.
	lease.await(t, 2)
	if _, early := second.counts(); early != 0 {
		t.Fatalf("the second agent asked for versions %d times while it contended for the lease", early)
	}
	v, _ := first.counts()
	first.await(t, v+1, "the first agent, elected")
	mu.Lock()
	firstStopped = true
	mu.Unlock()
	stopFirst()
	second.await(t, 1, "the second agent, after the first one stopped")
	if _, early := second.counts(); early != 0 {
		t.Fatalf("the second agent asked for versions %d times while the first one held the lease", early)
	}
}
