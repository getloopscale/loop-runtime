//go:build envtest

// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenancy_test

// The Tenant CR's cell on an API server that serves the platform's CRDs
// (operators/config/crd/bases). No operator runs: the tests prove what the API server holds
// after signup, an admin pin and a project create, each through the API's own code.
//
// Run: KUBEBUILDER_ASSETS=<envtest binaries> go test -tags envtest ./internal/k8s/tenancy/
// (ci.yml, the api shard of the go job).

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/tenancy"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/placement/placementadapter"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/tenantprovisioning"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

const tenantNamespace = "loop-runtime-system"

// cluster is one API server with the platform's CRDs and the namespace of the Tenant CRs.
type cluster struct {
	tenants *tenancy.TenantCRManager
	reader  client.Client
	dynamic dynamic.Interface
}

func startCluster(t *testing.T) *cluster {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{
		// api/internal/k8s/tenancy → repository root.
		CRDDirectoryPaths:     []string{filepath.Join(wd, "..", "..", "..", "..", "operators", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest (KUBEBUILDER_ASSETS=%q): %v", os.Getenv("KUBEBUILDER_ASSETS"), err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	return newCluster(t, cfg)
}

func newCluster(t *testing.T, cfg *rest.Config) *cluster {
	t.Helper()
	typed, err := k8s.NewTypedClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	scheme, err := k8s.NewScheme()
	if err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNamespace}}); err != nil {
		t.Fatalf("create namespace %s: %v", tenantNamespace, err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &cluster{tenants: &tenancy.TenantCRManager{Client: typed, BuildConcurrency: 2}, reader: admin, dynamic: dyn}
}

func (c *cluster) tenant(t *testing.T, tenantID string) apiv1.Tenant {
	t.Helper()
	var got apiv1.Tenant
	if err := c.reader.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: tenantID}, &got); err != nil {
		t.Fatalf("get Tenant %s: %v", tenantID, err)
	}
	return got
}

// cellOf is spec.cellID of the tenant's Tenant CR, or why it could not be read.
func (c *cluster) cellOf(tenantID string) (string, error) {
	var got apiv1.Tenant
	err := c.reader.Get(context.Background(), client.ObjectKey{Namespace: tenantNamespace, Name: tenantID}, &got)
	return got.Spec.CellID, err
}

// pinner is the admin pin as production wires it (cmd/setup_server.go): the database move,
// then the merge patch of spec.cellID on the Tenant CR.
func (c *cluster) pinner(cells *tenantCells) *placement.CellPinner {
	return placement.NewCellPinner(cells).WithTenantCRPatcher(placementadapter.NewTenantCRCellPatcher(c.dynamic, tenantNamespace))
}

// tenantCells is the tenants table's cell_id column: what signup writes and the pin moves.
type tenantCells struct {
	mu    sync.Mutex
	cells map[string]string
}

func (s *tenantCells) set(tenantID, cellID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cells == nil {
		s.cells = map[string]string{}
	}
	s.cells[tenantID] = cellID
}

func (s *tenantCells) get(tenantID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cells[tenantID]
}

func (s *tenantCells) PinTenantToCell(_ context.Context, tenantID, cellID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.cells[tenantID]
	if !ok {
		return "", placement.ErrTenantNotFound
	}
	s.cells[tenantID] = cellID
	return prev, nil
}

// signupStore writes the tenant row on the cell the placement picked.
type signupStore struct{ cells *tenantCells }

func (s signupStore) Provision(_ context.Context, cellID string, req tenantprovisioning.Request) (tenantprovisioning.Tenant, error) {
	s.cells.set(req.TenantID, cellID)
	return tenantprovisioning.Tenant{TenantID: req.TenantID, Slug: req.Slug, AccountID: req.AccountID, CellID: cellID, Role: "owner", Created: true}, nil
}

// onCell places every tenant on one cell.
type onCell string

func (c onCell) AssignAndExecute(ctx context.Context, fn func(context.Context, string) error) error {
	return fn(ctx, string(c))
}

// signUp creates a tenant through the provisioning route, as the console does at signup.
func (c *cluster) signUp(t *testing.T, cells *tenantCells, tenantID, cellID string) {
	t.Helper()
	h := tenantprovisioning.NewHandler(signupStore{cells: cells}, onCell(cellID), c.tenants, nil,
		func(error) bool { return false }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	body := `{"tenant_id":"` + tenantID + `","slug":"` + strings.TrimPrefix(tenantID, "tn-") + `","display_name":"Ana","owner_id":"u-1","account_id":"acct-1","first_team_of_owner":true}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tenantprovisioning.Route, strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup of %s: status %d %s, want 201", tenantID, rec.Code, rec.Body)
	}
}

func TestTenantCellOnAnAPIServer(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()

	// An admin pins a team that has no project yet. The Tenant CR was born at signup, so
	// the pin finds it and moves the database and the CR together.
	t.Run("a pin right after signup moves the database and the Tenant CR", func(t *testing.T) {
		cells := &tenantCells{}
		c.signUp(t, cells, "tn-pinned-at-signup", "cell-0")
		if got, err := c.cellOf("tn-pinned-at-signup"); err != nil || got != "cell-0" {
			t.Errorf("after signup the Tenant CR names %q (%v), want the placed cell-0", got, err)
		}

		prev, err := c.pinner(cells).Pin(ctx, "tn-pinned-at-signup", "cell-1")

		if err != nil {
			t.Fatalf("pin before the first project: %v", err)
		}
		if prev != "cell-0" || cells.get("tn-pinned-at-signup") != "cell-1" {
			t.Errorf("pin answered previous %q and left the database on %q, want cell-0 then cell-1", prev, cells.get("tn-pinned-at-signup"))
		}
		if got, err := c.cellOf("tn-pinned-at-signup"); err != nil || got != "cell-1" {
			t.Errorf("after the pin the Tenant CR names %q (%v), want cell-1", got, err)
		}
	})

	// A project create reads the tenant's cell, then ensures the Tenant CR. When an admin
	// pin lands between the two, the create carries the cell from before the pin, and the
	// CR must keep the pinned one: otherwise the database says cell-1 and the CR cell-0.
	t.Run("a project create does not move a tenant back from the cell it was pinned to", func(t *testing.T) {
		cells := &tenantCells{}
		c.signUp(t, cells, "tn-raced-by-a-project", "cell-0")
		if _, err := c.pinner(cells).Pin(ctx, "tn-raced-by-a-project", "cell-1"); err != nil {
			t.Fatalf("pin: %v", err)
		}

		// The plan changes too, so EnsureTenant writes the CR instead of finding it current.
		if err := c.tenants.EnsureTenant(ctx, "tn-raced-by-a-project", ports.TenantCRSpec{Plan: "pro", CellID: "cell-0"}); err != nil {
			t.Fatalf("EnsureTenant with the cell read before the pin: %v", err)
		}

		got := c.tenant(t, "tn-raced-by-a-project")
		if got.Spec.CellID != "cell-1" {
			t.Errorf("spec.cellID = %q after the project create, want cell-1, the cell of the pin", got.Spec.CellID)
		}
		if got.Spec.Plan != "pro" {
			t.Errorf("spec.plan = %q, want pro: the project create still applies the fields it owns", got.Spec.Plan)
		}
	})
}
