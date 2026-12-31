// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// commandGateway hands out its commands once and records every reply to them.
type commandGateway struct {
	mu       sync.Mutex
	cmds     []cellapi.Command
	deferred []string
	acked    []cellapi.Acknowledgement
	failed   []string
}

func (g *commandGateway) Claim(context.Context, int32) ([]cellapi.Command, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	cmds := g.cmds
	g.cmds = nil
	return cmds, nil
}

func (g *commandGateway) Acknowledge(_ context.Context, _ string, a cellapi.Acknowledgement) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.acked = append(g.acked, a)
	return nil
}

func (g *commandGateway) Defer(_ context.Context, _ string, d cellapi.Deferral) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deferred = append(g.deferred, d.Reason)
	return nil
}

func (g *commandGateway) Fail(_ context.Context, _ string, f cellapi.Failure) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failed = append(g.failed, f.Reason)
	return nil
}
func (g *commandGateway) Observe(context.Context, cellapi.Observation) (string, error) {
	return cellapi.OutcomeTaken, nil
}
func (g *commandGateway) ReportStatus(context.Context, cellapi.Status) (bool, error) {
	return false, nil
}
func (g *commandGateway) StatusVersions(_ context.Context, uids []string, _ []cellapi.CandidateRef) ([]int64, []cellapi.CandidateOutcome, error) {
	return make([]int64, len(uids)), noOutcomes(len(uids)), nil
}

// replies is what the agent answered for its commands.
type replies struct {
	deferred []string
	acked    []cellapi.Acknowledgement
	failed   []string
}

func (g *commandGateway) replies() replies {
	g.mu.Lock()
	defer g.mu.Unlock()
	return replies{
		deferred: append([]string(nil), g.deferred...),
		acked:    append([]cellapi.Acknowledgement(nil), g.acked...),
		failed:   append([]string(nil), g.failed...),
	}
}

var boundsIdentity = loopruntimev1.EnvironmentIdentity{
	TenantID: "tn-bounds", ProjectID: "bounds",
	EnvironmentUID: "0c000000-0000-4000-8000-0000000000b1",
}

// applyCommand is an apply of the revision of the environment of boundsIdentity at epoch 1.
func applyCommand(revision int64) cellapi.Command {
	snapshot := []byte(fmt.Sprintf("bounds %d", revision))
	sum := sha256.Sum256(snapshot)
	return cellapi.Command{
		ID: "1d000000-0000-4000-8000-0000000000b1", ClaimID: "1c000000-0000-4000-8000-0000000000b1",
		TenantID: boundsIdentity.TenantID, EnvironmentUID: boundsIdentity.EnvironmentUID,
		PlacementEpoch: 1, Revision: revision, Kind: cellapi.CommandApply, OperationKind: "deploy",
		OperationID: "10000000-0000-4000-8000-0000000000b1", SnapshotDigest: hex.EncodeToString(sum[:]), Snapshot: snapshot,
		RestoreGeneration: 1,
	}
}

// boundsTimeout is the --request-timeout of these tests.
const boundsTimeout = 2 * time.Second

// boundsConfig is the binary's configuration for these tests, with a short request timeout.
func boundsConfig(t *testing.T) config {
	t.Helper()
	cfg, err := loadConfig([]string{
		"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell",
		"--request-timeout=2s", "--health-probe-bind-address=0",
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// round runs one round of the agent addDelivery builds against restCfg, with the command,
// and returns the agent's replies and how long the round took. It fails the test when the
// round is still waiting after a minute.
func round(t *testing.T, restCfg *rest.Config, scheme *runtime.Scheme, cmd cellapi.Command) (replies, time.Duration) {
	t.Helper()
	cfg := boundsConfig(t)
	if cfg.requestTimeout != boundsTimeout {
		t.Fatalf("--request-timeout read as %s, want %s", cfg.requestTimeout, boundsTimeout)
	}
	mgr, err := ctrl.NewManager(restCfg, managerOptions(cfg, scheme))
	if err != nil {
		t.Fatal(err)
	}
	gateway := &commandGateway{cmds: []cellapi.Command{cmd}}
	agent, _, err := addDelivery(mgr, cfg, gateway)
	if err != nil {
		t.Fatalf("addDelivery = %v", err)
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := agent.Round(context.Background())
		done <- err
	}()
	guard := time.NewTimer(time.Minute)
	defer guard.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("round = %v", err)
		}
	case <-guard.C:
		t.Fatal("the agent's round is still waiting after a minute")
	}
	return gateway.replies(), time.Since(start)
}

// wantWaited fails the test unless a request that never answered ended at the request
// timeout: no sooner, and well before ten times it, so the bound is --request-timeout and
// not some other one.
func wantWaited(t *testing.T, took time.Duration) {
	t.Helper()
	if took < boundsTimeout || took >= 10*boundsTimeout {
		t.Fatalf("the round took %s, want at least the request timeout %s and below %s", took, boundsTimeout, 10*boundsTimeout)
	}
}

// The agent the binary adds reads the cell's registrations through a bounded client: a
// list that never answers costs the command one attempt, and the round goes on.
func TestAddDeliveryGivesTheAgentABoundedReader(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	got, took := round(t, hungAPIServer(t), scheme, applyCommand(1))
	if len(got.deferred) != 1 || !strings.Contains(got.deferred[0], "list the cell's registrations") || len(got.acked) != 0 || len(got.failed) != 0 {
		t.Fatalf("replies = %+v, want the command given back for the list that did not answer", got)
	}
	wantWaited(t, took)
}

// writeProxy is a proxy in front of an API server that passes every read and holds the
// answer to every write until its client gives up. With forward set the write reaches the
// API server first and only its answer is lost; without, the write never arrives.
type writeProxy struct {
	mu     sync.Mutex
	writes []string
}

func (p *writeProxy) held() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.writes...)
}

func newWriteProxy(t *testing.T, upstream *rest.Config, forward bool) (*writeProxy, *rest.Config) {
	t.Helper()
	target, err := url.Parse(upstream.Host)
	if err != nil {
		t.Fatal(err)
	}
	transport, err := rest.TransportFor(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
	p := &writeProxy{}
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			proxy.ServeHTTP(w, r)
			return
		}
		p.mu.Lock()
		p.writes = append(p.writes, r.Method)
		p.mu.Unlock()
		if forward {
			// The write reaches the API server with a context of its own, so the client
			// giving up does not cancel it; its answer goes nowhere.
			out := r.Clone(context.WithoutCancel(r.Context()))
			proxy.ServeHTTP(httptest.NewRecorder(), out)
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return p, &rest.Config{Host: srv.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
}

// boundsEnvironment registers the environment of boundsIdentity in the cell, with its App
// namespace, and returns the namespace's name.
func boundsEnvironment(t *testing.T, cell *celltest.Cell) string {
	t.Helper()
	ctx := context.Background()
	registry := cell.As(t, celltest.ServiceAccount(celltest.RegistrySA))
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bounds-env", Labels: map[string]string{
		"runtime.getloopscale.com/delivery-namespace": "true", "runtime.getloopscale.com/environment": boundsIdentity.EnvironmentUID,
		"runtime.getloopscale.com/tenant": boundsIdentity.TenantID, "policy.sigstore.dev/include": "true",
	}}}
	if err := registry.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "bounds-env", Namespace: celltest.PlatformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: boundsIdentity, CellID: "cell-0", Epoch: 1,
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
	return ns.Name
}

// The agent the binary adds creates the release through a bounded client: a create that
// never arrives and never answers ends at the request timeout, the read-back finds no
// release and gives the command back, and the round goes on.
func TestAddDeliveryGivesTheAgentABoundedWriter(t *testing.T) {
	cell := celltest.Start(t)
	boundsEnvironment(t, cell)
	proxy, restCfg := newWriteProxy(t, cell.ConfigAs(celltest.ServiceAccount(celltest.AgentSA)), false)
	got, took := round(t, restCfg, cell.Scheme, applyCommand(1))
	if held := proxy.held(); len(held) != 1 || held[0] != http.MethodPost {
		t.Fatalf("writes held = %q, want the one create", held)
	}
	if len(got.deferred) != 1 || !strings.Contains(got.deferred[0], "the release is not there after the write") || len(got.acked) != 0 || len(got.failed) != 0 {
		t.Fatalf("replies = %+v, want the command given back by the read-back after the write that did not answer", got)
	}
	wantWaited(t, took)
}

// An apply over the release that lands but whose answer never comes ends at the request
// timeout too, and the read-back then finds the command's revision and acknowledges it.
func TestTheAgentAcknowledgesAnApplyWhoseAnswerWasLost(t *testing.T) {
	cell := celltest.Start(t)
	ns := boundsEnvironment(t, cell)
	ctx := context.Background()
	admitDelivery(t, cell, ns)
	// Revision 1 as the agent wrote it before.
	if err := cell.As(t, celltest.ServiceAccount(celltest.AgentSA)).Create(ctx, &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: deliveryagent.ReleaseName, Namespace: ns},
		Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: boundsIdentity, Epoch: 1, Revision: 1, Snapshot: applyCommand(1).Snapshot},
	}, client.FieldOwner(deliveryagent.FieldOwner)); err != nil {
		t.Fatal(err)
	}
	proxy, restCfg := newWriteProxy(t, cell.ConfigAs(celltest.ServiceAccount(celltest.AgentSA)), true)
	cmd := applyCommand(2)
	got, took := round(t, restCfg, cell.Scheme, cmd)
	if held := proxy.held(); len(held) != 1 || held[0] != http.MethodPatch {
		t.Fatalf("writes held = %q, want the one apply", held)
	}
	var rel loopruntimev1.EnvironmentRelease
	if err := cell.Admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: deliveryagent.ReleaseName}, &rel); err != nil {
		t.Fatal(err)
	}
	if rel.Spec.Revision != 2 {
		t.Fatalf("the release holds revision %d, want the apply's 2 to have landed", rel.Spec.Revision)
	}
	want := cellapi.Acknowledgement{ResourceUID: string(rel.UID), Generation: rel.Generation, SnapshotDigest: cmd.SnapshotDigest}
	if len(got.acked) != 1 || len(got.deferred) != 0 || len(got.failed) != 0 ||
		got.acked[0].ResourceUID != want.ResourceUID || got.acked[0].Generation != want.Generation || got.acked[0].SnapshotDigest != want.SnapshotDigest {
		t.Fatalf("replies = %+v, want one acknowledgement %+v", got, want)
	}
	wantWaited(t, took)
}

// admitDelivery opens the namespace to releases of boundsIdentity at epoch 1, as the tenant
// controller does: the CellEnvironment parameter the admission policy reads (the namespace
// has the delivery label from its creation, boundsEnvironment). It returns once the policy holds the namespace to that parameter, which
// reaches the admission plugin through informers.
func admitDelivery(t *testing.T, cell *celltest.Cell, ns string) {
	t.Helper()
	ctx := context.Background()
	var namespace corev1.Namespace
	if err := cell.Admin.Get(ctx, client.ObjectKey{Name: ns}, &namespace); err != nil {
		t.Fatal(err)
	}
	if err := cell.As(t, celltest.ServiceAccount(celltest.RegistrySA)).Create(ctx, &loopruntimev1.CellEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: loopruntimev1.CellEnvironmentParameterName, Namespace: ns},
		Spec: loopruntimev1.CellEnvironmentSpec{
			Identity: boundsIdentity, CellID: "cell-0", Epoch: 1, NamespaceUID: string(namespace.UID), Role: loopruntimev1.NamespaceRoleApp,
			ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-pro"},
			Limits: loopruntimev1.EnvironmentLimits{
				MaxReplicas: 5, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"),
				ContainerEphemeralStorage: resource.MustParse("1Gi"),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	agent := cell.As(t, celltest.ServiceAccount(celltest.AgentSA))
	probe := &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: "admission-probe", Namespace: ns},
		Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: boundsIdentity, Epoch: 1, Revision: 1, Snapshot: []byte("probe")},
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := agent.Create(ctx, probe.DeepCopy(), client.DryRunAll)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("admission in %s does not take a release of epoch 1: %v", ns, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

var _ cellGateway = (*commandGateway)(nil)
