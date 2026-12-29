// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/tenancy"
)

func TestTheEnvironmentCreatorRegistersOnlyWithADatabase(t *testing.T) {
	deps := &K8sDeps{TenantCRMgr: &tenancy.TenantCRManager{}}
	plans := &store.PlanLimitsStore{}

	with := newEnvironmentCreator(config.Config{}, deps, nil, &db.PgxAdapter{}, plans)
	if with == nil || with.Registrar == nil || with.Plans == nil || with.Domains == nil {
		t.Fatalf("with a database the creator is %+v, want a registrar, the plan caps and the custom domains", with)
	}
	without := newEnvironmentCreator(config.Config{}, deps, nil, nil, nil)
	if without == nil || without.Registrar != nil || without.Plans != nil || without.Domains != nil {
		t.Fatalf("without a database the creator is %+v, want none of them", without)
	}
	cfg := config.Config{BaseDomain: "apps.example", LeanResources: true, CustomDomainTLS: "edge"}
	if c := newEnvironmentCreator(cfg, deps, nil, nil, nil); c.BaseDomain != "apps.example" || !c.LeanResources || !c.CustomDomainTLSAtEdge {
		t.Errorf("the creator has base domain %q, lean resources %v and custom domain TLS at the edge %v, want the renderer's",
			c.BaseDomain, c.LeanResources, c.CustomDomainTLSAtEdge)
	}
	if c := newEnvironmentCreator(config.Config{CustomDomainTLS: "cell"}, deps, nil, nil, nil); c.CustomDomainTLSAtEdge {
		t.Error("the creator puts a custom domain's TLS at the edge where the cell's Traefik ends it")
	}
	if newEnvironmentCreator(config.Config{}, nil, nil, nil, nil) != nil {
		t.Error("a creator was built without a Tenant CR manager")
	}
}

func TestTheEnvironmentRoutesCreateThroughTheCreator(t *testing.T) {
	envs := deliveryAwareEnvironments{TenantCRManager: &tenancy.TenantCRManager{}}
	if err := envs.AddEnvironment(context.Background(), "tn-a", "shop", "production"); err == nil {
		t.Error("an environment was created with no creator wired")
	}
}
