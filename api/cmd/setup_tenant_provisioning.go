// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"log/slog"
	"net/http"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/tenantprovisioning"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

// newTenantProvisioning builds /internal/v1/tenants, where loop-console creates a customer
// tenant at signup and team creation (#980). The tenant is written on the cross-tenant pool,
// as bootstrap writes one, in the transaction of the placement engine wirePlacement built,
// and the caller is authenticated by TokenReview on the cluster the API runs in, where the
// console runs. Nil, the route stays unregistered.
func newTenantProvisioning(cfg config.Config, crossTenant *db.PgxAdapter, engine tenantprovisioning.Placement, logger *slog.Logger) http.Handler {
	if len(cfg.TenantProvisioners) == 0 {
		logger.Info("tenant provisioning route off: LOOP_RUNTIME_TENANT_PROVISIONERS is empty", "component", "tenant-provisioning")
		return nil
	}
	if crossTenant == nil || engine == nil {
		logger.Warn("tenant provisioning route off: no cross-tenant database pool or placement engine", "component", "tenant-provisioning")
		return nil
	}
	reviewer, err := clusterTokenReviewer()
	if err != nil {
		logger.Error("tenant provisioning route off: cannot reach the cluster for token reviews", "component", "tenant-provisioning", "error", err)
		return nil
	}
	return tenantProvisioningRoute(cfg, &store.PostgresTenantProvisioningStore{DB: crossTenant}, engine, reviewer, logger)
}

// tenantProvisioningRoute puts the handler behind the workload authenticator, or answers nil
// when no service account may call it.
func tenantProvisioningRoute(cfg config.Config, tenants tenantprovisioning.Store, engine tenantprovisioning.Placement,
	reviewer workloadauth.Reviewer, logger *slog.Logger) http.Handler {
	if len(cfg.TenantProvisioners) == 0 {
		return nil
	}
	handler := tenantprovisioning.NewHandler(tenants, engine, placement.IsUnavailable, logger)
	return workloadauth.Require(reviewer, cfg.TenantProvisioners, logger)(handler)
}
