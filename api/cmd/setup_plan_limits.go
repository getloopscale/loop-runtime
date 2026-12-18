// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"log/slog"
	"net/http"

	"k8s.io/client-go/kubernetes"

	"github.com/getloopscale/loop-runtime/api/internal/config"
	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/planlimits"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
)

// newPlanLimits builds /internal/v1/tenants/{tenantID}/plan-limits: platform services that
// enforce a limit of the tenant's plan read it here (loopdatabases caps a customer database's
// size, getloopscale/loop-databases#18). The plan is read on the cross-tenant pool, as every
// plan lookup, and the caller is authenticated by TokenReview on the cluster the API runs in,
// which is where those services run. Nil, the route stays unregistered.
func newPlanLimits(cfg config.Config, crossTenant *db.PgxAdapter, logger *slog.Logger) http.Handler {
	if len(cfg.PlanLimitsReaders) == 0 {
		logger.Info("plan limits route off: LOOP_RUNTIME_PLAN_LIMITS_READERS is empty", "component", "plan-limits")
		return nil
	}
	if crossTenant == nil {
		logger.Warn("plan limits route off: no cross-tenant database pool", "component", "plan-limits")
		return nil
	}
	restCfg, err := k8s.RestConfig("", "")
	if err != nil {
		logger.Error("plan limits route off: cannot reach the cluster for token reviews", "component", "plan-limits", "error", err)
		return nil
	}
	clients, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		logger.Error("plan limits route off: cannot build the cluster client", "component", "plan-limits", "error", err)
		return nil
	}
	reviewer := workloadauth.TokenReviewer{Reviews: clients.AuthenticationV1().TokenReviews()}
	return planLimitsRoute(cfg, store.NewPlanLimitsStore(crossTenant), reviewer, logger)
}

// planLimitsRoute puts the handler behind the workload authenticator, or answers nil when no
// service account may read it.
func planLimitsRoute(cfg config.Config, limits planlimits.Store, reviewer workloadauth.Reviewer, logger *slog.Logger) http.Handler {
	if len(cfg.PlanLimitsReaders) == 0 {
		return nil
	}
	return workloadauth.Require(reviewer, cfg.PlanLimitsReaders, logger)(planlimits.NewHandler(limits, logger))
}
