// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package scalinghttp serves the scaling endpoints under /api/v1/scale: reading and
// changing the replica and resource envelope of a deployed service, bounded by
// the tenant's plan tier.
//
// Eighth family to leave the flat `routes` package (B-080, slice-31), and the
// first whose extraction hit a real symbol of the parent: `ProjectResult`. It
// turned out to be a type ALIAS the parent re-exports from `internal/domain`, so
// the family points at the real type and the coupling never existed — a
// distinction the fence could not have made, because it measures imports and an
// alias hides behind the package that declares it.
//
// Depends on two leaves and no sibling family: `httpio` for the response writers,
// `routestest` for request helpers, and that one only from _test.go.
package scalinghttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/getloopscale/loop-runtime/api/internal/correlation"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/descriptor"
	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/plantier"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	pkgdomain "github.com/getloopscale/loop-runtime/pkg/domain"
	"github.com/getloopscale/loop-runtime/pkg/enforcement"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// J-20 Scale plan v1.1 T1.1 absorption — server-authoritative cost preview,
// plan-tier KEDA gate, HPA bounds enforcement, audit log entry.
//
// The handler is the security boundary. Client UI (dashboard) mirrors the
// gates for UX but a Free user bypassing the dashboard via raw API MUST
// land in the same rejection codes here. The `apply` closure (set by
// api/cmd/setup_orchestrator.go) wraps `store.PostgresScalingStore.Upsert`
// inside withEnvironmentLock — concurrent scale calls on the same
// (tenant, project, env) tuple serialize via pg_advisory_xact_lock per
// CLAUDE.md Concurrency Model + EC-5 absorption.

// ScaleProjectStore abstracts project lookup for scale (DIP).
type ScaleProjectStore interface {
	GetByName(ctx context.Context, tenantID, name string) (*ports.ProjectResult, error)
}

// ScaleConfigInput is the routes-local mirror of store.ScalingConfig fields the
// handler emits. Defined here to avoid circular import (db package already
// imports routes for attestation_store wiring; routes cannot import db back).
type ScaleConfigInput struct {
	TenantID        string
	ProjectID       string
	Environment     string
	AppName         string
	MinReplicas     int32
	MaxReplicas     int32
	TargetCPUPct    *int32
	TargetMemoryPct *int32 // J-20 v1.1 T1.3 — HPA memory target
	ScaleToZero     bool
	UpdatedBy       string
}

// ScaleApplyFunc upserts the scaling config, returning (changed, error).
// Bootstrap (api/cmd/setup_orchestrator.go) provides the closure that converts
// ScaleConfigInput to store.ScalingConfig and calls store.PostgresScalingStore.Upsert
// inside withEnvironmentLock (EC-5 lock semantics).
type ScaleApplyFunc func(ctx context.Context, cfg ScaleConfigInput) (changed bool, err error)

// ScaleReplicasChecker mirrors build.PlanCapChecker (cross-package
// to avoid importing services here). Returns (allowed, planName, cap)
// for the given tenant + requested replica count.
//
// Red Team loop-console#101 absorption (2026-06-27): the scale endpoint
// previously had ZERO max-replica enforcement. A Starter-tier tenant
// could POST replicas:999 and the apply path would honor it (the
// build path enforced via this same checker, but the LIVE scale path
// bypassed it entirely). Wiring this checker here closes the bypass.
type ScaleReplicasChecker interface {
	CheckReplicasValue(ctx context.Context, tenantID string, requested int) (allowed bool, plan string, limit int, err error)
}

// ScaleAppLookup lists the apps a project has in an environment: the apps its
// ACTIVE release declares. projectName is the project's name, which is what
// releases store as project_id. No names (nil, nil) means the environment has no
// active release, so there is nothing to check the app against.
type ScaleAppLookup interface {
	DeployedAppNames(ctx context.Context, tenantID, projectName, env string) ([]string, error)
}

// ScaleDeliverer carries the stored scaling config of an environment to its
// running workloads, and reports what became of it.
type ScaleDeliverer interface {
	Deliver(ctx context.Context, tenantID, projectName, env string) (scaling.Delivery, error)
}

// ScaleOperator scales an environment registered for delivery (release.OperatorScale): the
// config is saved and its change of scale asked for through the outbox, and the cell's operator
// applies it as a revision. Such an environment has no GitOps Application to sync. An
// environment that is not registered is scaling.ErrNotRegisteredForDelivery, read under the
// environment's lock, and is scaled through GitOps.
type ScaleOperator interface {
	RequestScale(ctx context.Context, req scaling.OperatorScaleRequest) (scaling.OperatorScaleAnswer, error)
}

// ScaleHandler provides the HTTP handler for scaling operations.
type ScaleHandler struct {
	projects            ScaleProjectStore
	appLookup           ScaleAppLookup // optional — nil skips the declared-app check
	apply               ScaleApplyFunc // optional — when nil, falls back to stub-202 (legacy)
	kedaEnabled         bool
	progressiveDelivery bool                    // the render mode the ScaledObject name check follows
	planTierStore       pkgdomain.PlanTierStore // J-20 T1.1 — resolves tenant's canonical plan
	podCostPerHour      float64                 // J-20 T1.1 EC-2 — server-authoritative cost rate
	replicasChecker     ScaleReplicasChecker    // Red Team #101 — max-replica plan cap; nil disables
	deliverer           ScaleDeliverer          // optional: nil stores the config for the next deploy
	operator            ScaleOperator           // optional: nil scales every environment through GitOps
	// Issue #137 — set by WaiveReplicaCapEnforcement so EnsureProductionWired
	// can tell "deliberately without a cap" from "somebody dropped the wiring".
	capEnforcementWaived bool
	capWaiveReason       string
}

// NewScaleHandler creates a new ScaleHandler.
//
// `apply` MAY be nil for unit tests that exercise validation paths
// without exercising persistence. Production wiring (api/cmd/setup_orchestrator.go)
// MUST pass a non-nil ScaleApplyFunc — call `EnsureProductionWired` at
// boot to assert this loudly (audit gap M02 #14 fix).
//
// Plan tier store + cost rate are wired via setters AFTER construction so
// existing call sites (and tests) compile unchanged. Production wiring at
// setup_orchestrator.go MUST call SetPlanTierStore so the canonical plan
// is resolved instead of fallback-Starter (EC-3 absorption — fail-closed
// against silent tier downgrade).
func NewScaleHandler(projects ScaleProjectStore, apply ScaleApplyFunc, kedaEnabled bool) *ScaleHandler {
	return &ScaleHandler{
		projects:       projects,
		apply:          apply,
		kedaEnabled:    kedaEnabled,
		podCostPerHour: enforcement.DefaultPodCostPerHour,
	}
}

// SetProgressiveDelivery tells the handler the mode the release renders in
// (Config.ProgressiveDelivery). It decides which autoscaled apps get a
// ScaledObject, whose name the request is checked by; unset, every autoscaled
// app is checked, the stricter answer.
func (h *ScaleHandler) SetProgressiveDelivery(on bool) {
	h.progressiveDelivery = on
}

// SetPlanTierStore wires the PlanTierStore used by Scale to resolve the
// tenant's canonical plan tier (matches ProjectHandler.SetPlanTierStore
// canonical from T2.3.b). Production setup MUST call this; tests MAY pass
// nil to exercise validation paths that don't depend on tier resolution.
func (h *ScaleHandler) SetPlanTierStore(s pkgdomain.PlanTierStore) {
	h.planTierStore = s
}

// SetReplicasChecker wires the per-plan replica cap checker used to
// reject /scale requests that exceed the tenant's plan limit. Red Team
// loop-console#101 (2026-06-27): scale endpoint had ZERO replica cap
// enforcement before this wiring — Starter tier could set replicas:999.
// Production setup at setup_orchestrator.go wires the same
// planLimiterCapAdapter used by the build path so both paths share one
// truth.
func (h *ScaleHandler) SetReplicasChecker(c ScaleReplicasChecker) {
	h.replicasChecker = c
}

// SetAppLookup wires the lookup that refuses a scale of an app the project does
// not have. Without it, any app name is accepted: the config is written and no
// workload ever reads it.
func (h *ScaleHandler) SetAppLookup(l ScaleAppLookup) {
	h.appLookup = l
}

// SetDeliverer wires what applies a stored config to the running workloads.
// Without it the config is only stored and the next deploy reads it.
func (h *ScaleHandler) SetDeliverer(d ScaleDeliverer) {
	h.deliverer = d
}

// SetOperator wires the scale of the environments registered for delivery. Without it a
// scale of such an environment takes the GitOps path, which changes nothing in its cell.
func (h *ScaleHandler) SetOperator(o ScaleOperator) {
	h.operator = o
}

// EnsureProductionWired panics if the handler was constructed without a
// non-nil ScaleApplyFunc. Call this from production boot (after wiring
// everything) so a regression that drops the apply closure crashes the
// process loudly at startup instead of silently degrading prod scaling
// to a stub-202 no-op. Tests intentionally pass nil and must not call
// this method.
//
// Audit gap M02 #14: previous code path could regress to stub silently
// if a refactor dropped the apply closure. This guard makes such a
// regression a fail-fast boot panic with a clear message.
func (h *ScaleHandler) EnsureProductionWired() {
	if h.apply == nil {
		panic("ScaleHandler.apply is nil — production must wire a ScaleApplyFunc; scaling would silently no-op (audit M02 #14)")
	}
	// Issue #137 — the same failure shape, on the second thing that can
	// silently vanish. The replica cap is nil-disabled by design, so production
	// depends entirely on setup_orchestrator.go calling SetReplicasChecker.
	// Drop that one line and every tenant may request any replica count with no
	// error anywhere: the cap does not fail, it evaporates.
	//
	// Enforcement genuinely cannot run in some boots — with no database there is
	// no PlanLimiter and therefore no plan to enforce. So the contract is not
	// "the checker must exist"; it is "the caller must have DECIDED". Wire the
	// checker, or waive it out loud. Silence is the only thing forbidden.
	if h.replicasChecker == nil && !h.capEnforcementWaived {
		panic("ScaleHandler.replicasChecker is nil and enforcement was not explicitly waived — " +
			"call SetReplicasChecker, or WaiveReplicaCapEnforcement(reason) if this boot genuinely " +
			"cannot enforce; otherwise the per-plan replica cap disables silently (issue #137)")
	}
}

// WaiveReplicaCapEnforcement records that this handler runs WITHOUT the
// per-plan replica cap, and why. It exists so that "no enforcement" is a
// statement someone made rather than a line someone forgot.
//
// The legitimate case is a boot with no database: no PlanLimiter can be built,
// so there is no plan to enforce. Reaching for this to silence the guard in a
// boot that could enforce is the regression the guard exists to catch.
func (h *ScaleHandler) WaiveReplicaCapEnforcement(reason string) {
	h.capEnforcementWaived = true
	h.capWaiveReason = reason
}

// scaleRequest is the JSON body for POST /api/v1/projects/{name}/scale.
type scaleRequest struct {
	Environment string `json:"environment"`
	App         string `json:"app"`
	Replicas    *int   `json:"replicas,omitempty"`
	Min         *int   `json:"min,omitempty"`
	Max         *int   `json:"max,omitempty"`
	CPU         *int   `json:"cpu,omitempty"`
	Memory      *int   `json:"memory,omitempty"` // J-20 v1.1 T1.3 — HPA memory target
}

// scaleResponse is the JSON response for a successful scale operation.
type scaleResponse struct {
	App            string            `json:"app"`
	Environment    string            `json:"environment"`
	Replicas       *int              `json:"replicas,omitempty"`
	Autoscaling    *scaleAutoscaling `json:"autoscaling,omitempty"`
	Status         string            `json:"status"`
	OperationID    string            `json:"operation_id,omitempty"` // the outbox's operation, for an environment registered for delivery
	MonthlyCostUSD float64           `json:"monthly_cost_usd"`       // J-20 v1.1 T1.1 EC-2 — server-authoritative
	PlanTier       string            `json:"plan_tier"`              // J-20 v1.1 — surfaces resolved tier for dashboard CTA
}

type scaleAutoscaling struct {
	Min          int  `json:"min"`
	Max          int  `json:"max"`
	CPUTarget    int  `json:"cpu_target"`
	MemoryTarget int  `json:"memory_target"` // J-20 v1.1 T1.3 — HPA memory target
	Cooldown     *int `json:"cooldown,omitempty"`
}

// Scale handles POST /api/v1/projects/{name}/scale.
//
// Plan v1.1 T1.1 wired closes EC-2 (server-authoritative cost), EC-3 (KEDA
// plan-tier gate), EC-4 (HPA bounds), EC-5 (lock via apply closure), and
// the audit log entry at the success path.
//
// Plan 2026-06-15-code-review-49-findings-remediation T3.1 (R2-F2 HIGH):
// previous monolith was CC=37. Per ADR D4 decomposed into 5 helpers
// (parseScaleRequest + resolveTier + enforceLimits + buildScaleResult +
// applyAndLog) — orchestrator below ≤ CC 12 + each helper ≤ CC 12.
func (h *ScaleHandler) Scale(w http.ResponseWriter, r *http.Request) {
	uc := auth.GetUserContext(r.Context())
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	name := chi.URLParam(r, "name")
	if name == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("project name is required"))
		return
	}

	req, hasFixed, hasAuto, perr := parseScaleRequest(r)
	if perr != nil {
		httpio.WriteLoopRuntimeError(w, perr)
		return
	}

	planTier, terr := plantier.Resolve(r.Context(), h.planTierStore, uc.TenantID)
	if terr != nil {
		httpio.WriteLoopRuntimeError(w, terr)
		return
	}

	if lerr := h.enforceLimits(r.Context(), &req, planTier, hasAuto, uc.TenantID); lerr != nil {
		httpio.WriteLoopRuntimeError(w, lerr)
		return
	}

	// Verify project exists (cross-tenant safety: GetByName scoped to tenant).
	project, gerr := h.projects.GetByName(r.Context(), uc.TenantID, name)
	if gerr != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if project == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewProjectNotFound(name))
		return
	}
	if aerr := h.checkDeclaredApp(r.Context(), uc.TenantID, name, &req); aerr != nil {
		httpio.WriteLoopRuntimeError(w, aerr)
		return
	}

	decision := h.buildScaleResult(&req, hasFixed, planTier, uc.TenantID, name, uc.UserID)
	// The check reads the config as a release renders it, equal bounds as fixed replicas.
	c := decision.cfg
	as := scaling.StoredAutoscaling(c.MinReplicas, c.MaxReplicas, c.ScaleToZero)
	if nerr := scaling.CheckScaledObjectName(name, req.App, h.progressiveDelivery, as); nerr != nil {
		httpio.WriteLoopRuntimeError(w, nerr)
		return
	}

	// Plan T2.2 fallback: when no apply closure wired (tests), return stub
	// 202 with the computed preview so callers still see canonical shape.
	if h.apply == nil {
		httpio.WriteJSON(w, http.StatusAccepted, decision.resp)
		return
	}

	if h.operator != nil {
		h.requestAndLog(w, r, &decision)
		return
	}
	h.applyAndLog(w, r, &decision)
}

// requestAndLog saves the config and asks for its change of scale through the outbox, in one
// transaction, and answers 202 with the operation: the cell's operator applies it as a new
// revision, and the decision worker ends it. The same Idempotency-Key asks for the same
// operation again. An environment that is not registered for delivery is scaled through
// GitOps (applyAndLog), after the same admission.
func (h *ScaleHandler) requestAndLog(w http.ResponseWriter, r *http.Request, d *scaleDecision) {
	if refusal := h.admit(r.Context(), d); refusal != nil {
		w.Header().Set("Retry-After", strconv.Itoa(int(placement.CapacityRetryAfter.Seconds())))
		httpio.WriteLoopRuntimeError(w, refusal)
		return
	}
	c := d.cfg
	answer, err := h.operator.RequestScale(r.Context(), scaling.OperatorScaleRequest{
		Config: store.ScalingConfig{
			TenantID: c.TenantID, ProjectID: c.ProjectID, Environment: c.Environment, AppName: c.AppName,
			MinReplicas: c.MinReplicas, MaxReplicas: c.MaxReplicas,
			TargetCPUPct: c.TargetCPUPct, TargetMemoryPct: c.TargetMemoryPct, ScaleToZero: c.ScaleToZero,
			UpdatedBy: c.UpdatedBy,
		},
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		CorrelationID:  correlation.Read(r),
	})
	if errors.Is(err, scaling.ErrNotRegisteredForDelivery) {
		h.saveAndDeliver(w, r, d)
		return
	}
	if err != nil {
		var te *loopruntimeerrors.LoopRuntimeError
		if !errors.As(err, &te) {
			slog.Error("scale: the operation of an environment registered for delivery was not asked for",
				"tenant_id", c.TenantID, "project", c.ProjectID, "environment", c.Environment, "app", c.AppName, "error", err)
			te = loopruntimeerrors.ErrInternalError
		}
		httpio.WriteLoopRuntimeError(w, te)
		return
	}
	d.resp.Status, d.resp.OperationID = "pending", answer.OperationID
	slog.Info("scale.requested",
		"tenant_id", c.TenantID, "project", c.ProjectID, "environment", c.Environment, "app", c.AppName,
		"plan_tier", string(d.planTier), "replicas", d.effectiveReplicas, "scale_to_zero", d.scaleToZero,
		"monthly_cost_usd", d.resp.MonthlyCostUSD, "changed", answer.Changed, "operation_id", answer.OperationID,
	)
	httpio.WriteJSON(w, http.StatusAccepted, d.resp)
}

// checkDeclaredApp refuses an app the environment's active release does not
// declare, naming the apps it does. A config for an unknown app scales nothing
// and still answers 200, which hides a typo or a client's wrong default.
func (h *ScaleHandler) checkDeclaredApp(ctx context.Context, tenantID, projectName string, req *scaleRequest) *loopruntimeerrors.LoopRuntimeError {
	if h.appLookup == nil {
		return nil
	}
	names, err := h.appLookup.DeployedAppNames(ctx, tenantID, projectName, req.Environment)
	if err != nil {
		slog.Error("scale: the project's apps cannot be read; refusing the request",
			"tenant_id", tenantID, "project", projectName, "environment", req.Environment, "error", err)
		return loopruntimeerrors.ErrInternalError
	}
	if len(names) == 0 || slices.Contains(names, req.App) {
		return nil
	}
	return loopruntimeerrors.NewLoopRuntimeError("APP_NOT_FOUND", fmt.Sprintf(
		"app '%s' not found in project '%s' (%s); its apps are: %s",
		req.App, projectName, req.Environment, strings.Join(names, ", ")))
}

// parseScaleRequest decodes the request body and validates its shape. It
// returns the request (environment defaulted to production), which of the two
// modes it asks for, and the LoopRuntimeError to write when it is refused.
func parseScaleRequest(r *http.Request) (req scaleRequest, hasFixed, hasAuto bool, err *loopruntimeerrors.LoopRuntimeError) {
	if decErr := json.NewDecoder(r.Body).Decode(&req); decErr != nil {
		return req, false, false, loopruntimeerrors.ErrInvalidRequest.Wrap("invalid JSON body")
	}
	if req.Environment == "" {
		req.Environment = "production"
	}
	hasFixed, hasAuto = req.mode()
	return req, hasFixed, hasAuto, req.validate(hasFixed, hasAuto)
}

// mode reports whether the request asks for fixed replicas, autoscaling, or
// (invalidly) both or neither.
func (req *scaleRequest) mode() (fixed, auto bool) {
	fixed = req.Replicas != nil
	auto = req.Min != nil || req.Max != nil || req.CPU != nil || req.Memory != nil
	return fixed, auto
}

// validate returns the first reason the request is refused, or nil.
func (req *scaleRequest) validate(fixed, auto bool) *loopruntimeerrors.LoopRuntimeError {
	if req.App == "" {
		return loopruntimeerrors.ErrMissingField.Wrap("app name is required")
	}
	if err := validateScaleMode(fixed, auto); err != nil {
		return err
	}
	return req.validateReplicaBounds(fixed)
}

// validateScaleMode requires exactly one of the two modes.
func validateScaleMode(fixed, auto bool) *loopruntimeerrors.LoopRuntimeError {
	switch {
	case fixed && auto:
		return loopruntimeerrors.ErrInvalidRequest.Wrap(
			"cannot mix 'replicas' with 'min'/'max'/'cpu'/'memory': use 'replicas' for fixed scaling or autoscaling fields for autoscaling")
	case !fixed && !auto:
		return loopruntimeerrors.ErrMissingField.Wrap(
			"specify 'replicas' for fixed scaling or 'min'/'max'/'cpu'/'memory' for autoscaling")
	}
	return nil
}

// validateReplicaBounds refuses replica counts outside what the mode allows.
// Red Team loop-console#103: these are client input errors, answered as 400
// INVALID_REPLICAS, never as a 5xx.
func (req *scaleRequest) validateReplicaBounds(fixed bool) *loopruntimeerrors.LoopRuntimeError {
	switch {
	case fixed && *req.Replicas <= 0:
		return invalidReplicas("replicas must be > 0 (use 0 only via 'min: 0' on autoscaling, not 'replicas')")
	case req.Min != nil && *req.Min < 0:
		return invalidReplicas("autoscaling 'min' must be >= 0")
	case req.Max != nil && *req.Max <= 0:
		return invalidReplicas("autoscaling 'max' must be > 0")
	}
	return nil
}

func invalidReplicas(message string) *loopruntimeerrors.LoopRuntimeError {
	return loopruntimeerrors.NewLoopRuntimeError("INVALID_REPLICAS", message)
}

// enforceLimits applies the EC-3 KEDA tier gate + EC-4 HPA bounds. Server-
// side enforcement at the handler boundary; client UI mirrors for UX.
// Returns the first LoopRuntimeError to write, or nil when both gates pass.
func (h *ScaleHandler) enforceLimits(
	ctx context.Context,
	req *scaleRequest,
	planTier pkgdomain.PlanTier,
	hasAuto bool,
	tenantID string,
) *loopruntimeerrors.LoopRuntimeError {
	if err := h.enforceKEDA(req, planTier); err != nil {
		return err
	}
	// Red Team loop-console#101 absorption (2026-06-27): enforce the
	// per-plan max-replicas cap on EVERY mutation path, not just the
	// build path. The cap is the same one services.enforceScaling
	// already uses for loop-runtime deploy; wiring it here covers loop-runtime scale
	// + the dashboard scale form + any direct API client. Without
	// this, Starter tier could set replicas:999 and the apply path
	// honored it.
	if err := h.enforceReplicaCap(ctx, req, tenantID); err != nil {
		return err
	}
	if !hasAuto {
		return nil
	}
	return enforceHPABounds(req)
}

// enforceReplicaCap rejects a scale request whose effective replica
// count exceeds the tenant's plan cap. For fixed scaling, the cap
// gates `replicas`. For autoscaling, the cap gates `max` (the
// ceiling — what the cluster would actually scale TO under load).
// A nil checker disables enforcement (tests + legacy callsites). A cap that
// cannot be read refuses the request: the checker fails closed, and an
// unknown cap is never treated as no cap.
func (h *ScaleHandler) enforceReplicaCap(ctx context.Context, req *scaleRequest, tenantID string) *loopruntimeerrors.LoopRuntimeError {
	if h.replicasChecker == nil {
		return nil
	}
	var requested int
	switch {
	case req.Replicas != nil && *req.Replicas > 0:
		requested = *req.Replicas
	case req.Max != nil && *req.Max > 0:
		requested = *req.Max
	default:
		return nil
	}
	allowed, plan, cap, err := h.replicasChecker.CheckReplicasValue(ctx, tenantID, requested)
	if err != nil {
		slog.Error("scale: replica cap cannot be read; refusing the request",
			"tenant_id", tenantID, "app", req.App, "requested", requested, "error", err)
		var te *loopruntimeerrors.LoopRuntimeError
		if !errors.As(err, &te) {
			te = loopruntimeerrors.ErrPlatformDegraded
		}
		return te
	}
	if allowed {
		return nil
	}
	metrics.PlanLimitViolations.WithLabelValues("max_replicas_per_service", plan).Inc()
	return loopruntimeerrors.NewReplicasExceedPlan(plan, cap, requested, req.App)
}

// enforceKEDA implements EC-3: scale-to-zero (min == 0) requires plan
// tier ≥ Pro AND cluster KEDA enabled. Each check returns its own typed
// LoopRuntimeError so callers map to canonical HTTP status codes.
func (h *ScaleHandler) enforceKEDA(req *scaleRequest, planTier pkgdomain.PlanTier) *loopruntimeerrors.LoopRuntimeError {
	if req.Min == nil || *req.Min != 0 {
		return nil
	}
	if err := enforcement.AssertKEDAAllowed(string(planTier)); err != nil {
		return loopruntimeerrors.NewPlanUpgradeRequired("pro", string(planTier), "KEDA scale-to-zero")
	}
	if !h.kedaEnabled {
		return loopruntimeerrors.ErrInvalidRequest.Wrap(
			"scale-to-zero is not available on this cluster. Use min >= 1 for autoscaling, or contact support to enable scale-to-zero.")
	}
	return nil
}

// enforceHPABounds implements EC-4: cpu ∈ [10,95], memory ∈ [10,90]. Only
// active when the user supplied at least one of cpu / memory; defaults
// fall within the valid range and never trigger this gate.
func enforceHPABounds(req *scaleRequest) *loopruntimeerrors.LoopRuntimeError {
	if req.CPU != nil {
		if err := assertHPABounds(*req.CPU, valueOr(req.Memory, enforcement.DefaultHPAMemoryTarget)); err != nil {
			return err
		}
	}
	if req.Memory != nil && req.CPU == nil {
		// CPU defaulted later; validate memory in isolation against its
		// own bounds (cpu uses default 80 which is always valid).
		if err := assertHPABounds(valueOr(req.CPU, enforcement.DefaultHPACPUTarget), *req.Memory); err != nil {
			return err
		}
	}
	return nil
}

// assertHPABounds wraps enforcement.AssertHPATargetBounds + maps a typed
// HPATargetBoundsError to the canonical loopruntimeerrors factory (400). Generic
// enforcement errors degrade to ErrInvalidRequest.
func assertHPABounds(cpu, memory int) *loopruntimeerrors.LoopRuntimeError {
	err := enforcement.AssertHPATargetBounds(cpu, memory)
	if err == nil {
		return nil
	}
	var be *enforcement.HPATargetBoundsError
	if errors.As(err, &be) {
		return loopruntimeerrors.NewHPATargetBoundsViolated(be.Field, be.Min, be.Max, be.Got)
	}
	return loopruntimeerrors.ErrInvalidRequest.Wrap(err.Error())
}

// scaleDecision is what a validated scale request resolves to: the config to
// persist, the response to answer with, and the facts the audit line records.
type scaleDecision struct {
	cfg               ScaleConfigInput
	resp              scaleResponse
	planTier          pkgdomain.PlanTier
	effectiveReplicas int  // replicas the cost is computed for (max, for autoscaling)
	scaleToZero       bool // min is 0 (KEDA wiring at apply time)
}

// buildScaleResult composes the scaleDecision for both fixed-replicas and
// autoscaling modes.
func (h *ScaleHandler) buildScaleResult(
	req *scaleRequest,
	hasFixed bool,
	planTier pkgdomain.PlanTier,
	tenantID, projectName, userID string,
) scaleDecision {
	var effectiveReplicas int
	var scaleToZero bool
	resp := scaleResponse{
		App:         req.App,
		Environment: req.Environment,
		Status:      "acknowledged",
		PlanTier:    string(planTier),
	}

	var minR, maxR int32
	var cpuPtr, memPtr *int32

	if hasFixed {
		minR = int32(*req.Replicas)
		maxR = int32(*req.Replicas)
		resp.Replicas = req.Replicas
		effectiveReplicas = *req.Replicas
	} else {
		as := buildAutoscaling(req)
		resp.Autoscaling = as
		minR = int32(as.Min)
		maxR = int32(as.Max)
		c := int32(as.CPUTarget)
		cpuPtr = &c
		m := int32(as.MemoryTarget)
		memPtr = &m
		scaleToZero = as.Min == 0
		// Cost preview for HPA mode uses Max replicas as the conservative
		// estimate — the dashboard surfaces "up to $X/mo" copy per ADR D1.
		effectiveReplicas = as.Max
	}

	// EC-2 absorption: server-authoritative monthly cost.
	resp.MonthlyCostUSD = enforcement.ComputeMonthlyCost(effectiveReplicas, h.podCostPerHour)

	cfg := ScaleConfigInput{
		TenantID: tenantID,
		// B40 (CHG-2026-05-05-DOGFOOD-B40): persist with project NAME, not UUID.
		// CLAUDE.md "Project name vs project ID": CLI sends name as project_id
		// in builds; ScalingResolver consults app_scaling_config using
		// req.ProjectID which IS the name. Storing UUID here breaks the chain.
		ProjectID:       projectName,
		Environment:     req.Environment,
		AppName:         req.App,
		MinReplicas:     minR,
		MaxReplicas:     maxR,
		TargetCPUPct:    cpuPtr,
		TargetMemoryPct: memPtr,
		ScaleToZero:     scaleToZero,
		UpdatedBy:       userID,
	}
	return scaleDecision{
		cfg:               cfg,
		resp:              resp,
		planTier:          planTier,
		effectiveReplicas: effectiveReplicas,
		scaleToZero:       scaleToZero,
	}
}

// buildAutoscaling computes the canonical scaleAutoscaling block, filling
// what the request left out with the defaults (min 1, as the descriptor's; max
// replicas, CPU and memory targets; and the scale-to-zero cooldown when min is 0).
func buildAutoscaling(req *scaleRequest) *scaleAutoscaling {
	as := &scaleAutoscaling{
		Max:          valueOr(req.Max, enforcement.DefaultHPAMaxReplicas),
		CPUTarget:    valueOr(req.CPU, enforcement.DefaultHPACPUTarget),
		MemoryTarget: valueOr(req.Memory, enforcement.DefaultHPAMemoryTarget),
	}
	// A request that leaves min out keeps a replica: scale to zero is only an explicit min of
	// 0, which enforceKEDA checks (#1240).
	as.Min = valueOr(req.Min, descriptor.DefaultAutoscalingMin)
	if as.Min == 0 {
		cooldown := enforcement.DefaultScaleToZeroCooldownSeconds
		as.Cooldown = &cooldown
	}
	return as
}

// applyAndLog stores the config through the apply closure (EC-5: it wraps
// withEnvironmentLock around the Upsert via pg_advisory_xact_lock per
// Concurrency Model), delivers it to the running workloads, sets the final
// status and writes the audit slog entry for the metrics pipeline.
//
// The status says what happened to the workloads, not to the row:
//   - "applied": the config changed and was delivered to the running app;
//   - "no_change": the stored config already matched, and it was delivered
//     again, which repairs an earlier delivery that failed;
//   - "saved": nothing runs in the environment yet (or this API has nothing to
//     deliver with), so the next deploy is what reads the config;
//   - "queued", with 202: the manifests are pushed, and another operation of
//     the environment's ArgoCD Application held the sync back past the API's
//     wait. The queue syncs them once that operation ends; nothing has to be
//     sent again (#686).
//
// A delivery that fails is an error, never "applied": the config stays stored
// and the same request can be sent again.
func (h *ScaleHandler) applyAndLog(w http.ResponseWriter, r *http.Request, d *scaleDecision) {
	if refusal := h.admit(r.Context(), d); refusal != nil {
		w.Header().Set("Retry-After", strconv.Itoa(int(placement.CapacityRetryAfter.Seconds())))
		httpio.WriteLoopRuntimeError(w, refusal)
		return
	}
	h.saveAndDeliver(w, r, d)
}

// saveAndDeliver is applyAndLog past the admission.
func (h *ScaleHandler) saveAndDeliver(w http.ResponseWriter, r *http.Request, d *scaleDecision) {
	changed, err := h.apply(r.Context(), d.cfg)
	if err != nil {
		var te *loopruntimeerrors.LoopRuntimeError
		if errors.As(err, &te) {
			httpio.WriteLoopRuntimeError(w, te)
			return
		}
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	delivery, derr := h.deliver(r.Context(), d)
	if derr != nil {
		if derr.Code == loopruntimeerrors.ErrCellCapacityExhausted.Code {
			w.Header().Set("Retry-After", strconv.Itoa(int(placement.CapacityRetryAfter.Seconds())))
		}
		httpio.WriteLoopRuntimeError(w, derr)
		return
	}
	code := http.StatusOK
	switch {
	case delivery == scaling.DeliveryNone:
		d.resp.Status = "saved"
	case delivery == scaling.DeliveryQueued:
		d.resp.Status = "queued"
		code = http.StatusAccepted
	case changed:
		d.resp.Status = "applied"
	default:
		d.resp.Status = "no_change"
	}
	slog.Info("scale.applied",
		"tenant_id", d.cfg.TenantID,
		"project", d.cfg.ProjectID,
		"environment", d.cfg.Environment,
		"app", d.cfg.AppName,
		"plan_tier", string(d.planTier),
		"replicas", d.effectiveReplicas,
		"scale_to_zero", d.scaleToZero,
		"monthly_cost_usd", d.resp.MonthlyCostUSD,
		"changed", changed,
		"delivery", d.resp.Status,
	)
	httpio.WriteJSON(w, code, d.resp)
}

// ScaleCapacityAdmitter admits a scale on the tenant's cell before it is saved
// (*scaling.ReleaseScaler). A deliverer that implements it is asked first.
type ScaleCapacityAdmitter interface {
	AdmitScale(ctx context.Context, proposal scaling.ScaleProposal) error
}

// admit asks the deliverer, when it admits scales, whether the tenant's cell
// reaches the scale, before anything is saved (#1027). It returns the answer
// to a refusal. Any other failure of the check lets the scale through: the
// delivery admits it again before pushing.
func (h *ScaleHandler) admit(ctx context.Context, d *scaleDecision) *loopruntimeerrors.LoopRuntimeError {
	admitter, ok := h.deliverer.(ScaleCapacityAdmitter)
	if !ok {
		return nil
	}
	c := d.cfg
	err := admitter.AdmitScale(ctx, scaling.ScaleProposal{
		TenantID: c.TenantID, ProjectID: c.ProjectID, Environment: c.Environment, AppName: c.AppName,
		MinReplicas: c.MinReplicas, MaxReplicas: c.MaxReplicas,
		TargetCPUPct: c.TargetCPUPct, TargetMemoryPct: c.TargetMemoryPct, ScaleToZero: c.ScaleToZero,
	})
	var capacity *placement.CapacityError
	if errors.As(err, &capacity) {
		problem := capacity.Problem()
		return loopruntimeerrors.NewLoopRuntimeError(problem.Code,
			"The scale was not saved, and the running app was not changed. "+problem.Message)
	}
	if err != nil {
		slog.Warn("scale: capacity check failed; the delivery admits the scale before pushing",
			"tenant_id", c.TenantID, "project", c.ProjectID, "environment", c.Environment, "app", c.AppName, "error", err)
	}
	return nil
}

// deliver carries the stored config to the running workloads and reports
// whether there were any. It returns the error to answer with when the config
// was stored and could not be delivered.
func (h *ScaleHandler) deliver(ctx context.Context, d *scaleDecision) (scaling.Delivery, *loopruntimeerrors.LoopRuntimeError) {
	if h.deliverer == nil {
		return scaling.DeliveryNone, nil
	}
	delivery, err := h.deliverer.Deliver(ctx, d.cfg.TenantID, d.cfg.ProjectID, d.cfg.Environment)
	if err == nil {
		return delivery, nil
	}
	slog.Error("scale: config stored but not delivered to the running app",
		"tenant_id", d.cfg.TenantID, "project", d.cfg.ProjectID, "environment", d.cfg.Environment,
		"app", d.cfg.AppName, "error", err)
	var capacity *placement.CapacityError
	if errors.As(err, &capacity) {
		problem := capacity.Problem()
		return scaling.DeliveryNone, loopruntimeerrors.NewLoopRuntimeError(problem.Code,
			"The scale was saved but not applied to the running app, and nothing was pushed to it. "+problem.Message)
	}
	if errors.Is(err, scaling.ErrDeployInFlight) {
		return scaling.DeliveryNone, loopruntimeerrors.NewLoopRuntimeError(loopruntimeerrors.ErrDeployInProgress.Code,
			"the scale was saved, but a deploy of this environment is in progress, so it was not applied; send the request again when the deploy finishes")
	}
	return scaling.DeliveryNone, loopruntimeerrors.NewLoopRuntimeError(loopruntimeerrors.ErrPlatformDegraded.Code,
		"the scale was saved but could not be applied to the running app; send the request again")
}

// valueOr returns *p, or fallback when p is nil.
func valueOr(p *int, fallback int) int {
	if p == nil {
		return fallback
	}
	return *p
}
