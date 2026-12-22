// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/getloopscale/loop-runtime/pkg/domain"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// PlanLimitCheck names the metric an operation is limited by and how the
// tenant's current usage of it is counted.
type PlanLimitCheck struct {
	Metric string                   // e.g. "builds_per_month", "seats"
	Count  enforcement.UsageCounter // current usage for the tenant
}

// PlanLimits returns the HTTP middleware that gates an operation on the
// tenant's plan limit for check.Metric.
//
//   - nil limiter or no tenant on the request → pass through
//   - usage at or over the hard limit → 402 PLAN_LIMIT_EXCEEDED (wire contract)
//   - usage or plan unreadable → 503 PLATFORM_DEGRADED, never an allow
//
// The limit policy lives in pkg/enforcement; this adapter owns only the
// transport: extracting the tenant, the status codes and the 402 body.
func PlanLimits(
	limiter *enforcement.PlanLimiter,
	check PlanLimitCheck,
	tenantFrom func(r *http.Request) string,
	upgradeURL string,
	logger *slog.Logger,
) func(http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if limiter == nil {
				next.ServeHTTP(w, r)
				return
			}
			tenantID := tenantFrom(r)
			if tenantID == "" {
				next.ServeHTTP(w, r)
				return
			}

			result, err := limiter.CheckUsage(r.Context(), tenantID, check.Metric, check.Count)
			if err != nil {
				logger.Error("plan limit check failed; refusing the request",
					"tenant", tenantID, "metric", check.Metric, "error", err)
				errorshttp.WriteJSON(w, r, err)
				return
			}
			if !result.Allowed {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusPaymentRequired)
				if encErr := json.NewEncoder(w).Encode(planLimitExceededBody(result, upgradeURL)); encErr != nil {
					logger.Error("write plan limit response", "tenant", tenantID, "error", encErr)
				}
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// WritePlanLimitExceeded answers 402 PLAN_LIMIT_EXCEEDED with the body the
// middleware writes, for a handler that checks a limit inside its own
// transaction (the team seats, #880).
func WritePlanLimitExceeded(w http.ResponseWriter, result enforcement.LimitResult, upgradeURL string) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	return json.NewEncoder(w).Encode(planLimitExceededBody(result, upgradeURL))
}

// planLimitExceededBody is the 402 body. Its field names are a stability
// contract with the CLI and the dashboard: add fields, never rename.
func planLimitExceededBody(result enforcement.LimitResult, upgradeURL string) map[string]interface{} {
	return map[string]interface{}{
		"code":        "PLAN_LIMIT_EXCEEDED",
		"message":     planLimitSentence(result) + " " + UpgradeAdvice(upgradeURL),
		"plan":        result.Plan,
		"limit":       result.Metric,
		"current":     result.Current,
		"max":         result.Limit,
		"upgrade_url": upgradeURL,
	}
}

// PlanLimitMessage is the refusal a person reads when a plan limit is reached:
// the limit, the usage and what to do. The commit status of a refused push
// carries it; its link travels beside it, in the status target.
func PlanLimitMessage(result enforcement.LimitResult) string {
	return planLimitSentence(result) + " " + UpgradeAdvice("")
}

func planLimitSentence(result enforcement.LimitResult) string {
	return fmt.Sprintf("Plan limit reached: %s allows %d %s (current: %d).",
		domain.PlanTier(result.Plan).DisplayName(), result.Limit, limitMetricDisplayName(result.Metric, result.Limit), result.Current)
}

// UpgradeAdvice is the sentence that closes a plan limit refusal. It names the
// upgrade address when that is one a person can open from anywhere: the CLI
// prints the message and has no link to follow. A path inside the console is
// left to the console, which links it.
func UpgradeAdvice(upgradeURL string) string {
	if strings.HasPrefix(upgradeURL, "https://") || strings.HasPrefix(upgradeURL, "http://") {
		return "Upgrade your plan at " + upgradeURL + " to continue."
	}
	return "Upgrade your plan to continue."
}

// limitMetricDisplayName is the product wording of a plan-limit metric, in the singular for a
// limit of one ("allows 1 environment", not "1 environments").
func limitMetricDisplayName(metric string, limit int) string {
	plural, singular := metric, strings.TrimSuffix(metric, "s")
	switch metric {
	case "services_per_project":
		plural, singular = "services per project", "service per project"
	case "builds_per_month":
		plural, singular = "builds per month", "build per month"
	case "seats":
		plural, singular = "team members", "team member"
	case "secrets_per_env":
		plural, singular = "secrets per environment", "secret per environment"
	case "environments":
		// Counted per project, without production (#257).
		plural, singular = "environments per project besides production", "environment per project besides production"
	}
	if limit == 1 {
		return singular
	}
	return plural
}

// ProjectUsageCounter returns a tenant's usage of a metric within one project.
type ProjectUsageCounter func(ctx context.Context, tenantID, project string) (int, error)

// maxProjectBody bounds how much of a request body the project gate reads.
const maxProjectBody = 1 << 20

// ProjectPlanLimits enforces a limit that applies to each project, for a request whose JSON
// body names the project in "project" (#257). The body is restored for the handler. A request
// with no project passes through, and the handler refuses it.
func ProjectPlanLimits(
	limiter *enforcement.PlanLimiter,
	metric string,
	count ProjectUsageCounter,
	tenantFrom func(r *http.Request) string,
	upgradeURL string,
	logger *slog.Logger,
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(io.LimitReader(r.Body, maxProjectBody))
			if err != nil {
				http.Error(w, "read request body", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var req struct {
				Project string `json:"project"`
			}
			if json.Unmarshal(raw, &req) != nil || req.Project == "" {
				next.ServeHTTP(w, r)
				return
			}
			check := PlanLimitCheck{Metric: metric, Count: func(ctx context.Context, tenantID string) (int, error) {
				return count(ctx, tenantID, req.Project)
			}}
			PlanLimits(limiter, check, tenantFrom, upgradeURL, logger)(next).ServeHTTP(w, r)
		})
	}
}
