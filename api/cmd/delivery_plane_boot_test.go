// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

// The boot of each delivery plane (#1912). With cells, which every install but prod-host has,
// zero connected cells stays fatal and production keeps requiring the Argo and Gitea
// credentials. With LOOP_RUNTIME_DELIVERY_PLANE=none the API boots without any of them, looks
// for no cell, and records new tenants as unplaced.

func cellsConfig() config.Config {
	return config.Config{Env: "production", DeliveryPlane: config.DeliveryPlaneCells}
}

func noDeliveryConfig() config.Config {
	return config.Config{Env: "production", DeliveryPlane: config.DeliveryPlaneNone}
}

func TestCellBootRefusal_ZeroCellsIsFatalWithCells(t *testing.T) {
	err := cellBootRefusal(0)

	if err == nil {
		t.Fatal("cellBootRefusal(0) = nil, want a refusal: an install with cells cannot boot without one")
	}
	for _, want := range []string{"ClusterCredential", config.DeliveryPlaneEnv + "=none"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}
	if cellBootRefusal(1) != nil {
		t.Error("cellBootRefusal(1) refused a connected cell")
	}
}

func TestBootsCellRouter_OnlyWithCells(t *testing.T) {
	if !bootsCellRouter(cellsConfig()) {
		t.Error("an install with cells does not look for cells: zero cells would no longer be fatal")
	}
	if !bootsCellRouter(config.Config{}) {
		t.Error("an install that names no delivery plane does not look for cells")
	}
	if bootsCellRouter(noDeliveryConfig()) {
		t.Error("an install without a delivery plane looks for cells and exits on finding none")
	}
}

func productionVars(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://loop_runtime_api@db:5432/loop_runtime")
	t.Setenv("LOOP_RUNTIME_ARGO_CALLBACK_SECRET", "")
}

func TestValidateProductionEnv_CellsStillRequireArgoAndGitea(t *testing.T) {
	productionVars(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	err := validateProductionEnv(cellsConfig(), logger)

	if err == nil {
		t.Fatal("validateProductionEnv = nil, want the missing Argo and Gitea credentials refused")
	}
	for _, want := range []string{"ARGOCD_TOKEN", "GITEA_TOKEN", "LOOP_RUNTIME_ARGO_CALLBACK_SECRET"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}
}

func TestValidateProductionEnv_NoDeliveryPlaneNeedsOnlyTheDatabase(t *testing.T) {
	productionVars(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := validateProductionEnv(noDeliveryConfig(), logger); err != nil {
		t.Fatalf("validateProductionEnv = %v, want nil: there is no Argo and no Gitea to reach", err)
	}
	t.Setenv("DATABASE_URL", "")
	if err := validateProductionEnv(noDeliveryConfig(), logger); err == nil {
		t.Error("validateProductionEnv = nil without DATABASE_URL, want a refusal")
	}
}

func TestBuildServerConfig_NoDeliveryPlaneRecordsTenantsAsUnplaced(t *testing.T) {
	w := quietWiring(t)
	w.cfg = noDeliveryConfig()
	w.crossTenant = &db.PgxAdapter{}

	sc := buildServerConfig(w)

	if _, ok := sc.CellPlacement.(*placement.UnplacedEngine); !ok {
		t.Errorf("CellPlacement = %T, want *placement.UnplacedEngine", sc.CellPlacement)
	}
	if sc.DeliveryPlane != config.DeliveryPlaneNone {
		t.Errorf("server DeliveryPlane = %q, want none", sc.DeliveryPlane)
	}
	if sc.CellDiscovery != nil {
		t.Errorf("CellDiscovery = %T, want none: there is no cell to discover", sc.CellDiscovery)
	}
}

func TestBuildServerConfig_CellsPlaceTenantsOnCells(t *testing.T) {
	w := quietWiring(t)
	w.cfg = cellsConfig()
	w.crossTenant = &db.PgxAdapter{}
	w.capacity = placement.NewRoundRobinEngine(nil, nil, 1)

	sc := buildServerConfig(w)

	if _, ok := sc.CellPlacement.(*placement.RoundRobinEngine); !ok {
		t.Errorf("CellPlacement = %T, want *placement.RoundRobinEngine", sc.CellPlacement)
	}
	if sc.DeliveryPlane.Delivers() != true {
		t.Errorf("server DeliveryPlane = %q, want cells", sc.DeliveryPlane)
	}
}

// Argo CD and Gitea have default URLs, so without this an install without a delivery plane
// would probe services it does not run and read degraded forever.
func TestSetupHealthServices_NoDeliveryPlaneProbesNoArgoOrGitea(t *testing.T) {
	cfg := noDeliveryConfig()
	cfg.ArgocdURL = "http://argocd-server.argocd.svc.cluster.local:80"
	cfg.GiteaURL = "http://gitea-http.loop-runtime-system.svc.cluster.local:3000"

	if got := setupHealthServices(cfg, nil, nil); len(got) != 0 {
		t.Errorf("health services = %d, want none without a delivery plane", len(got))
	}
	cells := cellsConfig()
	cells.ArgocdURL, cells.GiteaURL = cfg.ArgocdURL, cfg.GiteaURL
	if got := setupHealthServices(cells, nil, nil); len(got) != 2 {
		t.Errorf("health services with cells = %d, want Argo CD and Gitea", len(got))
	}
}
