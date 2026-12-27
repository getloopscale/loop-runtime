// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package projectshttp serves the project endpoints under /api/v1/projects: create,
// list, read and delete, plus the tenant-CR side effects a project carries.
//
// Sixteenth family to leave the flat `routes` package (B-080, slice-36).
//
// Its extraction is the one that forced the `pagination` leaf. Three helpers it
// shared with `environments` — and one it took from the parent — had been
// invisible while everything lived in one package; splitting the two families
// apart is what made the compiler refuse them.
package projectshttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/getloopscale/loop-runtime/api/internal/projects"
	"github.com/getloopscale/loop-runtime/api/internal/validation"
	"log/slog"
	"net/http"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/pagination"
	"github.com/getloopscale/loop-runtime/api/internal/plantier"
	pkgdomain "github.com/getloopscale/loop-runtime/pkg/domain"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/correlation"
	auditctx "github.com/getloopscale/loop-runtime/api/internal/middleware/audit"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

var (
	// ErrProjectExists is an alias for ports.ErrProjectExists (backward compatibility).
	ErrProjectExists = ports.ErrProjectExists
)

// Type aliases for backward compatibility -- canonical definitions are in domain/.
type (
	CreateProjectInput  = ports.CreateProjectInput
	ProjectResult       = ports.ProjectResult
	ProjectSummary      = ports.ProjectSummary
	ProjectStore        = ports.ProjectStore
	TenantCRSpec        = ports.TenantCRSpec
	TenantCRManager     = ports.TenantCRManager
	ProjectDeleteInput  = projects.ProjectDeleteInput
	ProjectDeleteOutput = projects.ProjectDeleteOutput
)

// DeletionScheduler records project deletions for the deletion worker and reads them back
// (#1011). Schedule returns the running deletion of the same project and environment when
// there is one, so a repeated DELETE is the same operation.
type DeletionScheduler interface {
	Schedule(ctx context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error)
	Get(ctx context.Context, tenantID, id string) (*ports.ProjectDeletion, error)
	ListActive(ctx context.Context, tenantID string) ([]ports.ProjectDeletion, error)
}

// EnvironmentEnsurer creates the environment a new project needs.
//
// Declared HERE rather than imported from the family that also declares it: a Go
// interface is structural, so the consumer naming exactly the method it calls is
// both idiomatic and the DIP shape the architecture rules ask for. Importing the
// sibling's copy would be the family→family edge the routes fence forbids, and
// the fence is right — the dependency the handler actually has is on ONE method,
// not on a package (B-080, slice-36).
type EnvironmentEnsurer interface {
	EnsureEnvironment(ctx context.Context, tenantID, project, envName string) error
}

// ProjectHandler provides HTTP handlers for project operations.
type ProjectHandler struct {
	store         ports.ProjectStore
	crMgr         TenantCRManager
	deletions     DeletionScheduler
	envEnsurer    EnvironmentEnsurer // T4.1: auto-create production env on POST /api/v1/projects
	cellResolver  TenantCellResolver
	planTierStore pkgdomain.PlanTierStore // T2.3.b: resolves tenant's canonical plan instead of hardcoded "starter"
}

// NewProjectHandler creates a new ProjectHandler.
func NewProjectHandler(store ports.ProjectStore, crMgr TenantCRManager) *ProjectHandler {
	return &ProjectHandler{store: store, crMgr: crMgr}
}

// SetDeletions wires the deletion scheduler the DELETE routes record deletions in.
func (h *ProjectHandler) SetDeletions(d DeletionScheduler) {
	h.deletions = d
}

// SetPlanTierStore wires the PlanTierStore used by Create to resolve the
// tenant's canonical plan before EnsureTenant. T2.3.b of plan
// 2026-06-11-code-review-remediation v1.2 — closes H7 CRITICAL silent
// downgrade by replacing the literal `Plan: "starter"` with a real DB
// lookup via pkg/ports.ResolvePlanTier (ADR D4).
//
// Production main.go MUST call this with the canonical store. Tests
// that don't set it fall back to PlanTierStarter (matching pre-T2.3.b
// behavior so the wider test suite keeps passing during transition).
func (h *ProjectHandler) SetPlanTierStore(s pkgdomain.PlanTierStore) {
	h.planTierStore = s
}

// TenantCellResolver reads the cell the engine placed a tenant on (tenants.cell_id).
type TenantCellResolver interface {
	GetTenantCellID(ctx context.Context, tenantID string) (string, error)
}

// SetTenantCellResolver wires the lookup Create uses so the Tenant CR it creates
// names the tenant's placed cell instead of the CRD default (#412).
func (h *ProjectHandler) SetTenantCellResolver(r TenantCellResolver) {
	h.cellResolver = r
}

// SetEnvEnsurer wires the EnvironmentEnsurer used by Create to auto-create
// the canonical `production` environment for every new project per ADR D4
// of plan 2026-06-09-m2-operator-canonical-fix v1.4 (Vercel-style: every
// project has production from day 1). Called from main.go after all deps
// are ready. When unset (e.g., unit tests that only exercise the project
// store path), Create skips the env-auto-create step and behaves identically
// to the pre-T4.1 handler — preserves backwards-compatibility with the
// existing happy-path test suite.
func (h *ProjectHandler) SetEnvEnsurer(e EnvironmentEnsurer) {
	h.envEnsurer = e
}

// List handles GET /api/v1/projects.
// Returns all projects for the authenticated tenant.
func (h *ProjectHandler) List(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	// Plan 2026-06-08-dashboard-screens-review-fixes T2.1 + ADR D2:
	// switched to the summary variant so the dashboard /projects table
	// renders M2-accurate "Live envs" count + status-derived StatusDot
	// without an N+1 client-side fanout. Response is wire-format
	// additive — legacy consumers (CLI `loopscale project list`) ignore the
	// extra fields per Rule 5.
	projects, err := h.store.ListByTenantWithSummary(ctx, uc.TenantID)
	if err != nil {
		slog.Error("failed to list projects with summary",
			"tenant_id", uc.TenantID,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	// Plan 2026-06-08-dashboard-screens-review-fixes T2.3 + ADR D8:
	// pagination scaffold via Go-side slicing. limit defaults to 50,
	// offset defaults to 0, limit hard-capped at 100 (defense vs
	// scan-of-tenant DoS). Tenant ceiling (Team plan = 10 projects ×
	// 20 envs = 200 envs aggregate) makes SQL-side LIMIT/OFFSET overkill;
	// Go-side slicing is honest pagination for current scale. Defer
	// cursor-based pagination to v1.x (plan §ADR D8 "Cursor rejected").
	// `total` field carries the UNPAGINATED count so the dashboard can
	// render "Showing N of M" + "Load more" affordances (J-17 lesson).
	if err := h.attachDeletions(ctx, uc.TenantID, projects); err != nil {
		slog.Error("failed to read project deletions", "tenant_id", uc.TenantID, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	total := len(projects)
	limit, offset := pagination.ParsePaginationParams(r)
	from, to := pagination.SliceWindow(total, limit, offset)
	httpio.WriteJSON(w, http.StatusOK, map[string]interface{}{
		"projects": projects[from:to],
		"total":    total,
	})
}

// Get handles GET /api/v1/projects/{name}.
// Returns a single project by name with the same enriched summary shape as
// the list endpoint (env_count + apps_count + last_deploy_status +
// latest_framework). T6.1 of plan 2026-06-08-pre-release-test-rigor: detail
// endpoint MUST be by-construction consistent with list endpoint so the
// dashboard's project-detail page renders the same metrics that drove the
// list view. Implemented as ListByTenantWithSummary + in-memory filter (KISS,
// reuses the single optimized SQL round-trip; O(n) over a tenant's project
// count — microseconds for typical ≤100 projects/tenant).
func (h *ProjectHandler) Get(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	name := chi.URLParam(r, "name")
	if name == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("project name is required"))
		return
	}

	summaries, err := h.store.ListByTenantWithSummary(ctx, uc.TenantID)
	if err != nil {
		slog.Error("failed to list projects with summary",
			"tenant_id", uc.TenantID,
			"project", name,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	for i := range summaries {
		if summaries[i].Name == name {
			one := summaries[i : i+1]
			if err := h.attachDeletions(ctx, uc.TenantID, one); err != nil {
				slog.Error("failed to read project deletions", "tenant_id", uc.TenantID, "project", name, "error", err)
				httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
				return
			}
			httpio.WriteJSON(w, http.StatusOK, one[0])
			return
		}
	}
	httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewProjectNotFound(name))
}

// createProjectRequest is the JSON request body for POST /api/v1/projects.
type createProjectRequest struct {
	Name string                   `json:"name"`
	Apps []map[string]interface{} `json:"apps,omitempty"`
}

// Create handles POST /api/v1/projects.
func (h *ProjectHandler) Create(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	var req createProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest)
		return
	}

	// Validate name (RFC 1123)
	if !validation.IsRFC1123Name(req.Name) {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidName.Wrap("project name must be lowercase, alphanumeric, and may contain hyphens"))
		return
	}
	// #1428: every object the renderer makes for an app is named <project>-<app>; a longer
	// project name leaves no room for any app name in the 63 characters those names hold.
	if len(req.Name) > manifests.MaxProjectName {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidName.Wrap(fmt.Sprintf(
			"project name has %d characters, and may have at most %d, so that its apps' object names fit 63 characters", len(req.Name), manifests.MaxProjectName)))
		return
	}

	// B-059: declare the resource id for the audit row. project.deleted
	// carries the name from its URL; project.created carried nothing.
	auditctx.SetResourceID(ctx, req.Name)

	// Create project in DB
	result, err := h.store.CreateProject(ctx, CreateProjectInput{
		TenantID:  uc.TenantID,
		Name:      req.Name,
		CreatedBy: uc.UserID,
	})
	if err != nil {
		if errors.Is(err, ErrProjectExists) {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrProjectExists)
			return
		}
		// M4: a typed *LoopRuntimeError from the store (e.g. PROJECTS_EXCEED_PLAN → 422)
		// must surface as-is, not be collapsed to a 500. The store already counted
		// the cap atomically + incremented the violation metric.
		var te *loopruntimeerrors.LoopRuntimeError
		if errors.As(err, &te) {
			httpio.WriteLoopRuntimeError(w, te)
			return
		}
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	// Create/update Tenant CR in Kubernetes — this triggers the TenantController
	// which provisions Gitea repos, ArgoCD apps, namespaces, RBAC, and NetworkPolicies.
	// ADR-0006 Invariant D: fail loud at ownership boundaries — silent failure here
	// causes cascading deploy failures (namespace not found, ArgoCD app missing).
	//
	// T2.3.b of plan 2026-06-11-code-review-remediation v1.2: resolve the
	// tenant's canonical Plan via pkg/ports.ResolvePlanTier (ADR D4)
	// instead of hardcoding "starter". Pre-T2.3.b code had:
	//     EnsureTenant(ctx, uc.TenantID, TenantCRSpec{Plan: "starter"})
	// which silently downgraded paying Pro/Team tenants on reconnect (H7
	// CRITICAL from /loop-code-review).
	//
	// Failure modes (per ADR D4 contract):
	//   - planTierStore nil          → transition fallback "starter"
	//                                  (production main.go MUST wire it)
	//   - ResolvePlanTier ErrUnknown → 503 PLATFORM_DEGRADED
	//                                  (NEVER silent downgrade)
	//   - any other store error      → 503 PLATFORM_DEGRADED
	planTier, terr := plantier.Resolve(ctx, h.planTierStore, uc.TenantID)
	if terr != nil {
		httpio.WriteLoopRuntimeError(w, terr)
		return
	}
	planValue := planTier.String()
	cellID, cerr := h.tenantCell(ctx, uc.TenantID)
	if cerr != nil {
		slog.Error("failed to resolve the tenant's cell", "tenant_id", uc.TenantID, "error", cerr.Error())
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap(
			fmt.Sprintf("tenant placement unavailable for %s — retry or contact support", uc.TenantID),
		))
		return
	}
	if err := h.crMgr.EnsureTenant(ctx, uc.TenantID, TenantCRSpec{Plan: planValue, CellID: cellID}); err != nil {
		slog.Error("failed to ensure tenant CR",
			"tenant_id", uc.TenantID,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap(
			fmt.Sprintf("tenant infrastructure provisioning failed for %s — retry or contact support", uc.TenantID),
		))
		return
	}

	// T4.1 of plan 2026-06-09-m2-operator-canonical-fix v1.4 (ADR D4 —
	// Vercel-style "every project has production from day 1"): auto-create
	// the canonical `production` environment immediately after the project
	// row + Tenant CR are in place. Without this, the user has to manually
	// create the env via the dashboard before the first deploy works —
	// the LIVE friction documented in
	// feedback_m2_canonical_drift_operator_renderer.
	//
	// The EnvironmentEnsurer writes the `environments` PG row + appends to
	// Tenant.Spec.Environments (TenantEnvironmentEntry.Project=req.Name,
	// Name="production"). TenantController then cascades into Environment
	// CR creation; EnvironmentController.reconcileNamespace (T3.1) computes
	// the canonical M2 namespace `loop-runtime-<tenant>-<project>-production`.
	//
	// EC-5 / R8 honest disclosure: the strict PG-tx-first/K8s-after
	// ordering described in the plan TDD body (lines 569-579) would
	// require a Store-level transaction refactor (BeginTx → INSERT
	// projects → INSERT environments → K8s call → COMMIT-or-ROLLBACK).
	// The current Store API exposes CreateProject as a single
	// auto-committed operation, so a K8s failure leaves the project row
	// committed. Per Unbreakable Rule 3 this is documented as a known
	// follow-up: tracked in the implementation contract known_followups
	// list. The functional contract (production env exists after a
	// successful POST) is preserved; the rollback path is deferred.
	// #124 (qa-dogfood-cleanup-2026-06-21 T4.2 / ADR-Q5): seed BOTH
	// canonical permanent environments — production AND preview — at
	// project.created. The legacy single-env seed (production only)
	// surfaced as a UI inconsistency (Environments view listed only
	// production while the model + QA doc J-10 + add-secret dialog
	// (#127) all expect both to be PaaS-permanent). Iteration order
	// is fixed by pkgdomain.PermanentEnvs so the dashboard renders
	// deterministically. Partial-failure note: if production seeds
	// OK but preview fails, the project remains usable (production
	// is the legacy-compat target); the preview row can be backfilled
	// via the migration shipped in T4.2 of the plan. Preview seeding
	// is non-fatal because the Vercel/Netlify model treats preview as
	// derived from PR existence, so an absent preview is recoverable.
	if h.envEnsurer != nil {
		for _, envName := range pkgdomain.PermanentEnvs {
			if err := h.envEnsurer.EnsureEnvironment(ctx, uc.TenantID, req.Name, envName); err != nil {
				// Production failure is fatal; preview failure is logged
				// + tolerated (deferred backfill via migration).
				if envName == pkgdomain.DefaultPermanentEnv {
					slog.Error("failed to auto-create production environment",
						"tenant_id", uc.TenantID,
						"project", req.Name,
						"error", err.Error(),
					)
					httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrPlatformDegraded.Wrap(
						fmt.Sprintf("production environment auto-create failed for project %q — retry or contact support", req.Name),
					))
					return
				}
				slog.Warn("preview permanent env seed failed — project remains usable; backfill on next project.update or via migration",
					"tenant_id", uc.TenantID,
					"project", req.Name,
					"env", envName,
					"error", err.Error(),
				)
			}
		}
	}

	httpio.WriteJSON(w, http.StatusCreated, result)
}

// Delete handles DELETE /api/v1/projects/{name}: it records the deletion of the whole
// project and answers 202 with it. The deletion worker carries it out (#1011).
func (h *ProjectHandler) Delete(w http.ResponseWriter, r *http.Request) {
	h.scheduleDeletion(w, r, chi.URLParam(r, "name"), "")
}

// DeleteEnvironment handles DELETE /api/v1/projects/{name}/environments/{env}: it records
// the deletion of one environment of the project and answers 202 with it.
func (h *ProjectHandler) DeleteEnvironment(w http.ResponseWriter, r *http.Request) {
	env := chi.URLParam(r, "env")
	if env == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("environment is required"))
		return
	}
	h.scheduleDeletion(w, r, chi.URLParam(r, "name"), env)
}

// scheduleDeletion answers the DELETE with the deletion that covers it: a new one, or the
// one already running for the project and environment, so a repeated DELETE (a client
// retry, a double click) is the same operation.
func (h *ProjectHandler) scheduleDeletion(w http.ResponseWriter, r *http.Request, name, env string) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	if h.deletions == nil {
		slog.Error("project delete handler called but the deletion scheduler is not configured")
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if name == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("project name is required"))
		return
	}

	project, err := h.store.GetByName(ctx, uc.TenantID, name)
	if err != nil {
		slog.Error("project lookup failed", "project", name, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if project == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewProjectNotFound(name))
		return
	}

	deletion, err := h.deletions.Schedule(ctx, ports.ProjectDeletionRequest{
		TenantID:      uc.TenantID,
		ProjectID:     project.ID,
		ProjectName:   name,
		Environment:   env,
		RequestedBy:   uc.UserID,
		CorrelationID: correlation.Read(r),
	})
	if err != nil {
		slog.Error("project delete: record the deletion", "project", name, "environment", env, "error", err)
		httpio.WriteLoopRuntimeError(w, errDeletionNotRecorded)
		return
	}
	status := deletion.Status()
	w.Header().Set("Location", status.StatusURL)
	httpio.WriteJSON(w, http.StatusAccepted, status)
}

// errDeletionNotRecorded is what a DELETE answers when the deletion could not be recorded:
// nothing was deleted, and the same DELETE can be sent again.
var errDeletionNotRecorded = loopruntimeerrors.ErrPlatformDegraded.Wrap(
	"the deletion could not be recorded and nothing was deleted; send the same DELETE again")

// GetDeletion handles GET /api/v1/project-deletions/{id}. A finished deletion stays
// readable, so a client that polls late learns that it is done.
func (h *ProjectHandler) GetDeletion(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}
	if h.deletions == nil {
		slog.Error("project deletion status called but the deletion scheduler is not configured")
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	id := chi.URLParam(r, "id")
	deletion, err := h.deletions.Get(ctx, uc.TenantID, id)
	if err != nil {
		slog.Error("project deletion lookup failed", "deletion_id", id, "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if deletion == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewProjectDeletionNotFound(id))
		return
	}
	httpio.WriteJSON(w, http.StatusOK, deletion.Status())
}

// attachDeletions sets the running deletion on each project that has one.
func (h *ProjectHandler) attachDeletions(ctx context.Context, tenantID string, summaries []ProjectSummary) error {
	if h.deletions == nil || len(summaries) == 0 {
		return nil
	}
	running, err := h.deletions.ListActive(ctx, tenantID)
	if err != nil {
		return err
	}
	byProject := make(map[string]ports.ProjectDeletionStatus, len(running))
	for _, d := range running {
		// A deletion of the whole project says more than one of an environment.
		if current, ok := byProject[d.ProjectName]; !ok || (current.Environment != "" && d.Environment == "") {
			byProject[d.ProjectName] = d.Status()
		}
	}
	for i := range summaries {
		if status, ok := byProject[summaries[i].Name]; ok {
			summaries[i].Deletion = &status
		}
	}
	return nil
}

// tenantCell returns the tenant's placed cell, or "" when no resolver is wired (the
// Tenant CR then takes the CRD default, the pre-#412 behaviour).
func (h *ProjectHandler) tenantCell(ctx context.Context, tenantID string) (string, error) {
	if h.cellResolver == nil {
		return "", nil
	}
	return h.cellResolver.GetTenantCellID(ctx, tenantID)
}
