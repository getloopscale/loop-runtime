// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/tenancy"
)

func TestTheEnvironmentCreatorRegistersOnlyWithADatabase(t *testing.T) {
	deps := &K8sDeps{TenantCRMgr: &tenancy.TenantCRManager{}}
	plans := &store.PlanLimitsStore{}

	with := newEnvironmentCreator(deps, nil, &db.PgxAdapter{}, plans)
	if with == nil || with.Registrar == nil || with.Plans == nil {
		t.Fatalf("with a database the creator is %+v, want a registrar and the plan caps", with)
	}
	without := newEnvironmentCreator(deps, nil, nil, nil)
	if without == nil || without.Registrar != nil || without.Plans != nil {
		t.Fatalf("without a database the creator is %+v, want neither", without)
	}
	if newEnvironmentCreator(nil, nil, nil, nil) != nil {
		t.Error("a creator was built without a Tenant CR manager")
	}
}

func TestTheEnvironmentRoutesCreateThroughTheCreator(t *testing.T) {
	envs := deliveryAwareEnvironments{TenantCRManager: &tenancy.TenantCRManager{}}
	if err := envs.AddEnvironment(context.Background(), "tn-a", "shop", "production"); err == nil {
		t.Error("an environment was created with no creator wired")
	}
}
