// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// commandGateway hands out its commands once and records the reasons of the deferrals.
type commandGateway struct {
	mu       sync.Mutex
	cmds     []cellapi.Command
	deferred []string
}

func (g *commandGateway) Claim(context.Context, int32) ([]cellapi.Command, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	cmds := g.cmds
	g.cmds = nil
	return cmds, nil
}

func (g *commandGateway) Acknowledge(context.Context, string, cellapi.Acknowledgement) error {
	return nil
}

func (g *commandGateway) Defer(_ context.Context, _ string, d cellapi.Deferral) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deferred = append(g.deferred, d.Reason)
	return nil
}

func (g *commandGateway) Fail(context.Context, string, cellapi.Failure) error { return nil }
func (g *commandGateway) ReportStatus(context.Context, cellapi.Status) (bool, error) {
	return false, nil
}
func (g *commandGateway) StatusVersions(_ context.Context, uids []string) ([]int64, error) {
	return make([]int64, len(uids)), nil
}

func (g *commandGateway) deferrals() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.deferred...)
}

var boundsIdentity = loopruntimev1.EnvironmentIdentity{
	TenantUID: "0a000000-0000-4000-8000-0000000000b1", ProjectUID: "0b000000-0000-4000-8000-0000000000b1",
	EnvironmentUID: "0c000000-0000-4000-8000-0000000000b1",
}

// applyCommand is an apply of revision 1 of the environment of boundsIdentity at epoch 1.
func applyCommand() cellapi.Command {
	snapshot := []byte("bounds")
	sum := sha256.Sum256(snapshot)
	return cellapi.Command{
		ID: "1d000000-0000-4000-8000-0000000000b1", ClaimID: "1c000000-0000-4000-8000-0000000000b1",
		TenantID: boundsIdentity.TenantUID, EnvironmentUID: boundsIdentity.EnvironmentUID,
		PlacementEpoch: 1, Revision: 1, Kind: cellapi.CommandApply, OperationKind: "deploy",
		OperationID: "10000000-0000-4000-8000-0000000000b1", SnapshotDigest: hex.EncodeToString(sum[:]), Snapshot: snapshot,
	}
}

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

// round runs one round of the agent addDelivery builds against restCfg and returns the
// reasons the agent deferred its commands with. It fails the test when the round is still
// waiting after a minute.
func round(t *testing.T, restCfg *rest.Config, scheme *runtime.Scheme) []string {
	t.Helper()
	cfg := boundsConfig(t)
	mgr, err := ctrl.NewManager(restCfg, managerOptions(cfg, scheme))
	if err != nil {
		t.Fatal(err)
	}
	gateway := &commandGateway{cmds: []cellapi.Command{applyCommand()}}
	agent, _, err := addDelivery(mgr, cfg, gateway)
	if err != nil {
		t.Fatalf("addDelivery = %v", err)
	}
	done := make(chan error, 1)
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
	return gateway.deferrals()
}

// The agent the binary adds reads the cell's registrations through a bounded client: a
// list that never answers costs the command one attempt, and the round goes on.
func TestAddDeliveryGivesTheAgentABoundedReader(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	got := round(t, hungAPIServer(t), scheme)
	if len(got) != 1 || !strings.Contains(got[0], "list the cell's registrations") {
		t.Fatalf("deferrals = %q, want the command given back for the list that did not answer", got)
	}
}

// writesHang puts a proxy in front of the API server at upstream that passes every read and
// holds every write until its client gives up.
func writesHang(t *testing.T, upstream *rest.Config) *rest.Config {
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
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			proxy.ServeHTTP(w, r)
			return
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
	return &rest.Config{Host: srv.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
}

// The agent the binary adds writes the release through a bounded client: a write that never
// answers leaves the outcome to the read-back, which finds no release and gives the command
// back, and the round goes on.
func TestAddDeliveryGivesTheAgentABoundedWriter(t *testing.T) {
	cell := celltest.Start(t)
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bounds-env"}}
	if err := cell.Admin.Create(ctx, ns); err != nil {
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
	if err := cell.Admin.Create(ctx, reg); err != nil {
		t.Fatal(err)
	}
	got := round(t, writesHang(t, cell.ConfigAs(celltest.ServiceAccount(celltest.AgentSA))), cell.Scheme)
	if len(got) != 1 || !strings.Contains(got[0], "the release is not there after the write") {
		t.Fatalf("deferrals = %q, want the command given back by the read-back after the write that did not answer", got)
	}
}

var _ cellGateway = (*commandGateway)(nil)
