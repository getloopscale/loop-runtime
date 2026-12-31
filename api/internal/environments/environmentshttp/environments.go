// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package environmentshttp serves the environment endpoints under
// /api/v1/environments: the per-project deploy targets and their readiness.
//
// Seventeenth family to leave the flat `routes` package (B-080, slice-36),
// extracted alongside `projects` because the two shared four helpers and a pile
// of type aliases — separating one without the other would have moved the
// coupling rather than removed it.
package environmentshttp

import (
	"context"
	"encoding/json"
	"errors"

	"fmt"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/validation"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/correlation"
	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/pagination"

	"github.com/go-chi/chi/v5"

	auditctx "github.com/getloopscale/loop-runtime/api/internal/middleware/audit"
	auth "github.com/getloopscale/loop-runtime/api/internal/middleware/auth"
	pkgdomain "github.com/getloopscale/loop-runtime/pkg/domain"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// T1.3 of deep-review-remediation-plan (closes find_arch_001 + find_dep_routes_type_hub partial):
// canonical types live in domain/. Aliases preserve back-compat with
// handler code in this file.
type (
	EnvironmentEntry  = ports.EnvironmentEntry
	EnvironmentDetail = ports.EnvironmentDetail
	EnvProjectInfo    = ports.EnvProjectInfo
)

// EnvironmentManager abstracts environment operations on the Tenant CRD.
// In production, this is the TenantCRManager. In tests, a fake.
//
// M2 v1.2 (2026-06-07): the write/lookup methods carry an explicit
// `project` argument. The canonical 3-segment namespace
// `loop-runtime-<tenant>-<project>-<env>` is computed by `pkg/naming` and is
// the source of truth for routing post-M2. Legacy callers (Phase 2/3
// of the M2 plan) may pass `project=""` during the cascade; the
// operator preserves backward compatibility for tuples that landed
// before the M2 migration (ADR D2 — production legacy).
type EnvironmentManager interface {
	ListEnvironments(ctx context.Context, tenantID string) ([]EnvironmentEntry, error)
	AddEnvironment(ctx context.Context, tenantID, project, envName string) error
	GetEnvironmentDetail(ctx context.Context, tenantID, project, envName string) (*EnvironmentDetail, error)
}

// EnvironmentCreator creates an environment on the path its tenant's cell delivers by and
// reports where it was placed (environments.DeliveryRegistration).
type EnvironmentCreator interface {
	CreateEnvironment(ctx context.Context, tenantID, project, envName string) (ports.CreatedEnvironment, error)
}

// EnvKPILookup enriches the environments list with the dashboard KPI
// signals (last_deploy timestamp + git commit SHA) that come from the
// releases table. Implementations resolve "the latest ACTIVE release per
// environment for a tenant". J-10 v1.1 LIVE catch 2026-06-07.
//
// LatestActivePerEnv returns a map keyed by project and environment. Missing
// entries mean "no ACTIVE release yet" — the dashboard renders honest "—".
type EnvKPILookup interface {
	LatestActivePerEnv(ctx context.Context, tenantID string) (map[EnvRef]EnvKPI, error)
}

// EnvRef names one environment of one project. Projects share environment
// names, so the name alone does not identify an environment.
type EnvRef struct {
	Project string
	Name    string
}

// EnvKPI is the subset of release data the dashboard renders. Kept minimal
// to avoid coupling routes to release_wrapper internals.
type EnvKPI struct {
	LastDeploy    string // ISO-8601 timestamp
	LastDeploySha string // git commit SHA (full)
}

// EnvReadinessLookup reads the ready replicas the readiness poller recorded for
// the environments of the given projects of a tenant.
type EnvReadinessLookup interface {
	ReadyReplicasPerEnv(ctx context.Context, tenantID string, projects []string) (map[EnvRef]EnvReadiness, error)
}

// EnvReadiness is one observation of an environment's ready replicas.
type EnvReadiness struct {
	Replicas int
	At       string // RFC 3339, UTC
}

// PreviewSlotLookup reads preview slots for a tenant.
//
// 2026-06-07 per-project model (migration 000028): a tenant can have
// N preview slots — one per project. ListPreviewSlots returns all
// rows; the dashboard renders one preview row per project.
type PreviewSlotLookup interface {
	// ListPreviewSlots returns ALL preview slots for a tenant — one
	// row per project that has had a preview at any time. Empty
	// slice means the tenant has no projects with preview history;
	// returning nil is allowed too.
	ListPreviewSlots(ctx context.Context, tenantID string) ([]PreviewSlotInfo, error)
}

// PreviewSlotInfo is the subset of preview_slot the dashboard renders.
// ActivePRNumber == nil means "no active preview" — the dashboard
// renders "No active branch" empty state.
type PreviewSlotInfo struct {
	ProjectID       string  `json:"project_id"`
	ActivePRNumber  *int32  `json:"active_pr_number,omitempty"`
	ActiveBranch    *string `json:"active_branch,omitempty"`
	ActiveReleaseID *string `json:"active_release_id,omitempty"`
	URL             *string `json:"url,omitempty"`
	UpdatedAt       string  `json:"updated_at"`
}

// EnvProjectLookup gates the cross-tenant project validation for the M2
// per-(project, env) API contract. Implementations MUST scope the query
// to (tenant_id, name) — never just by name — otherwise user of tenant A
// can target a project of tenant B by naming it verbatim and create an
// Environment on the wrong namespace (EC-1 of plan v1.2, the
// SEPA-CRITICAL security gate).
//
// Returns (true, nil) when the (tenant, project) tuple exists; (false, nil)
// when it doesn't (404 path); error for I/O failure (500 path).
//
// Nil EnvProjectLookup on the handler is intentionally permitted so
// test fixtures and no-database boots keep working without DB plumbing. Production wiring (api/cmd/main.go)
// MUST inject a real implementation backed by the projects table.
type EnvProjectLookup interface {
	ProjectExistsForTenant(ctx context.Context, tenantID, projectName string) (bool, error)
}

// EnvironmentDeletions records the deletion of one environment of a project through the
// scheduler the project routes use (projects.EnvironmentDeletions), so an environment delete
// is the same operation whichever route a client calls (#1031).
type EnvironmentDeletions interface {
	// ScheduleEnvironment records the deletion of in.Environment of the project named
	// in.ProjectName, or returns the one already running for it.
	ScheduleEnvironment(ctx context.Context, in ports.ProjectDeletionRequest) (ports.ProjectDeletion, error)
	// ActiveEnvironment returns the running deletion of the environment, or nil.
	ActiveEnvironment(ctx context.Context, tenantID, project, environment string) (*ports.ProjectDeletion, error)
}

// EnvironmentHandler provides HTTP handlers for environment operations.
type EnvironmentHandler struct {
	envMgr       EnvironmentManager
	creator      EnvironmentCreator      // optional: nil creates through envMgr and answers without the cell
	kpiLookup    EnvKPILookup            // optional — nil means "skip enrichment" (legacy + tests)
	slotLookup   PreviewSlotLookup       // optional — nil → preview block omitted from List response
	projectStore EnvProjectLookup        // M2: cross-tenant project gate (EC-1)
	deletions    EnvironmentDeletions    // records DELETE as a project deletion of the environment (#1031)
	gitopsPaths  GitOpsPathPreparer      // optional: nil leaves the directory to the first release
	readiness    EnvReadinessLookup      // optional: nil leaves replicas_ready out of List
	emptiness    EnvEmptinessLookup      // optional: nil never answers an environment Empty
	health       EnvDeliveryHealthLookup // optional: nil lists no pause and no components
}

// EnvDeliveryHealthLookup reads, in one query, the pause and the components of every
// environment of a tenant registered for delivery (store.PostgresDeliveryOutbox.EnvironmentsHealth).
type EnvDeliveryHealthLookup interface {
	EnvironmentsHealth(ctx context.Context, tenantID string) ([]ports.DeliveryEnvironmentHealth, error)
}

// WithDeliveryHealth makes List answer the pause and the components of each environment
// registered for delivery.
func (h *EnvironmentHandler) WithDeliveryHealth(l EnvDeliveryHealthLookup) *EnvironmentHandler {
	h.health = l
	return h
}

// addDeliveryHealth sets the pause and the components of each listed environment registered
// for delivery. Unlike the KPI signals, a failed read fails the list: an environment listed
// as running while it is paused would be a false answer, not a missing one.
func (h *EnvironmentHandler) addDeliveryHealth(ctx context.Context, tenantID string, envs []EnvironmentEntry) error {
	if h.health == nil {
		return nil
	}
	healths, err := h.health.EnvironmentsHealth(ctx, tenantID)
	if err != nil {
		return err
	}
	byRef := make(map[EnvRef]ports.DeliveryEnvironmentHealth, len(healths))
	for _, hl := range healths {
		byRef[EnvRef{Project: hl.ProjectID, Name: hl.Environment}] = hl
	}
	for i := range envs {
		hl, ok := byRef[EnvRef{Project: envs[i].Project, Name: envs[i].Name}]
		if !ok {
			continue
		}
		envs[i].Paused = hl.Pause.Requested
		if !hl.ComponentsReported {
			continue
		}
		components := make([]ports.EnvironmentComponent, 0, len(hl.Components))
		for _, c := range hl.Components {
			components = append(components, ports.EnvironmentComponent{Name: c.Name, State: c.State, Reason: c.Reason})
		}
		envs[i].Components = components
	}
	return nil
}

// EnvironmentStatusEmpty is the status of an environment whose last app was removed: it is
// alive and serves nothing until the next deploy (#1999).
const EnvironmentStatusEmpty = "empty"

// EnvEmptinessLookup tells whether an environment's last app was removed
// (store.PostgresDeliveryOutbox.EnvironmentEmpty). With no project named, every environment of
// the name must be Empty.
type EnvEmptinessLookup interface {
	EnvironmentEmpty(ctx context.Context, tenantID, project, environment string) (bool, error)
}

// WithEmptiness makes Get answer status "empty" for an environment whose last app was removed.
func (h *EnvironmentHandler) WithEmptiness(l EnvEmptinessLookup) *EnvironmentHandler {
	h.emptiness = l
	return h
}

// GitOpsPathPreparer writes the directory the Argo CD Application of an
// environment reads, so the Application compares clean before the first release.
type GitOpsPathPreparer interface {
	EnsureEnvironmentPath(ctx context.Context, tenantID, project, environment string) error
}

// WithGitOpsPathPreparer makes Create prepare the GitOps path of each new
// environment.
func (h *EnvironmentHandler) WithGitOpsPathPreparer(p GitOpsPathPreparer) *EnvironmentHandler {
	h.gitopsPaths = p
	return h
}

// NewEnvironmentHandler creates a new EnvironmentHandler.
// WithEnvironmentCreator creates environments through c, and the creation's answer carries
// the environment's cell and, when it was registered for delivery by operator, its UUID.
func (h *EnvironmentHandler) WithEnvironmentCreator(c EnvironmentCreator) *EnvironmentHandler {
	h.creator = c
	return h
}

func NewEnvironmentHandler(envMgr EnvironmentManager) *EnvironmentHandler {
	return &EnvironmentHandler{envMgr: envMgr}
}

// WithProjectLookup wires the per-tenant project validator. Without it,
// the Create / Delete / Get handlers degrade to legacy mode (skip the
// tenant-scoped project gate — EC-1 protection is bypassed). Production
// callers MUST wire this; tests with hard-coded fixtures may skip.
func (h *EnvironmentHandler) WithProjectLookup(p EnvProjectLookup) *EnvironmentHandler {
	h.projectStore = p
	return h
}

// WithDeletions wires the scheduler DELETE records the environment's deletion in.
func (h *EnvironmentHandler) WithDeletions(d EnvironmentDeletions) *EnvironmentHandler {
	h.deletions = d
	return h
}

// WithReadiness makes List answer the ready replicas of each environment.
func (h *EnvironmentHandler) WithReadiness(l EnvReadinessLookup) *EnvironmentHandler {
	h.readiness = l
	return h
}

// addReadyReplicas fills replicas_ready from the poller's snapshot. Best
// effort, like the other KPI fields: the list answers without it.
func (h *EnvironmentHandler) addReadyReplicas(ctx context.Context, tenantID string, envs []EnvironmentEntry) {
	if h.readiness == nil {
		return
	}
	var projects []string
	seen := map[string]bool{}
	for _, e := range envs {
		if e.Project != "" && !seen[e.Project] {
			seen[e.Project] = true
			projects = append(projects, e.Project)
		}
	}
	if len(projects) == 0 {
		return
	}
	observed, err := h.readiness.ReadyReplicasPerEnv(ctx, tenantID, projects)
	if err != nil {
		slog.Warn("environment ready replicas not read; replicas_ready omitted", "tenant_id", tenantID, "error", err.Error())
		return
	}
	for i := range envs {
		if o, ok := observed[EnvRef{Project: envs[i].Project, Name: envs[i].Name}]; ok {
			replicas := o.Replicas
			envs[i].ReplicasReady = &replicas
			envs[i].ReplicasReadyAt = o.At
		}
	}
}

// WithKPILookup wires an optional KPI lookup so List enriches the response
// with release_active-derived signals. Returns the handler for fluent setup.
func (h *EnvironmentHandler) WithKPILookup(lookup EnvKPILookup) *EnvironmentHandler {
	h.kpiLookup = lookup
	return h
}

// WithPreviewSlotLookup wires the single-slot preview source so List
// returns the {permanent[], preview{}} response shape (D7 of plan
// 2026-06-07-preview-as-category-single-slot-plan.md). When nil, the
// response retains the legacy {environments: [...]} shape so existing
// callers don't break — Phase 5 callers MUST wire this for the
// dashboard to render the preview row.
func (h *EnvironmentHandler) WithPreviewSlotLookup(lookup PreviewSlotLookup) *EnvironmentHandler {
	h.slotLookup = lookup
	return h
}

// createEnvironmentRequest is the JSON request body for POST /api/v1/environments.
//
// M2 v1.2 (2026-06-07): `Project` is REQUIRED. Empty value → 400
// INVALID_FIELD. The project is the user-friendly slug (`projects.name`),
// NOT the UUID (`projects.id`) — same convention as `loopscale deploy`
// (EC-3 of plan v1.2; the canonical "Project name vs project ID" rule
// in CLAUDE.md).
type createEnvironmentRequest struct {
	Name    string `json:"name"`
	Project string `json:"project"`
}

// List handles GET /api/v1/environments.
// Returns all environments for the authenticated tenant.
func (h *EnvironmentHandler) List(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	envs, err := h.envMgr.ListEnvironments(ctx, uc.TenantID)
	if err != nil {
		slog.Error("failed to list environments",
			"tenant_id", uc.TenantID,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	// Red Team loop-console#48 closure — A01:2021 Broken Access Control / CWE-639.
	// `?project=` was silently ignored server-side, letting a caller probe
	// for env names of projects outside their tenant. Canonical fix:
	//   1) Cross-tenant gate via projectStore (same EC-1 SEPA-CRITICAL
	//      pattern as Create) — return 404 PROJECT_NOT_FOUND when the
	//      project doesn't belong to the caller.
	//   2) Filter result set to entries whose Project matches OR the
	//      legacy production entry (empty Project) which is shared across
	//      projects per ADR D2.
	// Empty ?project= preserves the legacy J-10 dashboard shape (all envs).
	if projectFilter := strings.TrimSpace(r.URL.Query().Get("project")); projectFilter != "" {
		if h.projectStore != nil {
			exists, perr := h.projectStore.ProjectExistsForTenant(ctx, uc.TenantID, projectFilter)
			if perr != nil {
				slog.Error("failed to validate project filter",
					"tenant_id", uc.TenantID,
					"project", projectFilter,
					"error", perr.Error(),
				)
				httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
				return
			}
			if !exists {
				httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewLoopRuntimeError(
					"PROJECT_NOT_FOUND",
					fmt.Sprintf("project %q not found in your account", projectFilter)))
				return
			}
		}
		// Issue #142 — the legacy empty-Project entry is a FALLBACK for an
		// env name, not an addition to it.
		//
		// The original `e.Project == projectFilter || e.Project == ""` was
		// correct when written: before the #124 backfill the legacy row was
		// the ONLY row a tenant had, and dropping it hid a live environment.
		// After the backfill both rows exist for the same name, so the clause
		// that guaranteed visibility started guaranteeing a duplicate —
		// `production, preview, production, preview`.
		//
		// Deleting the legacy clause is NOT the fix: a tenant whose backfill
		// has not run carries only empty-Project rows and would get an empty
		// list. So: take the project-scoped row when it exists, fall back to
		// the legacy row for names that have no scoped row yet. Order of the
		// underlying list is preserved (the CR order is meaningful to the
		// dashboard); only the redundant legacy entries are dropped.
		scoped := make(map[string]bool, len(envs))
		for _, e := range envs {
			if e.Project == projectFilter {
				scoped[e.Name] = true
			}
		}
		filtered := envs[:0]
		for _, e := range envs {
			switch {
			case e.Project == projectFilter:
				filtered = append(filtered, e)
			case e.Project == "" && !scoped[e.Name]:
				// Legacy shared entry (ADR D2), and no backfilled row has
				// superseded it for this name.
				filtered = append(filtered, e)
			}
		}
		envs = filtered
	}

	// J-10 v1.1 LIVE catch 2026-06-07: enrich each entry with KPI signals
	// (last_deploy + last_deploy_sha) when a lookup is wired. Tolerant of
	// errors — KPI enrichment is best-effort, the list itself must always
	// succeed.
	if h.kpiLookup != nil {
		kpi, kpiErr := h.kpiLookup.LatestActivePerEnv(ctx, uc.TenantID)
		if kpiErr != nil {
			// Log but do not fail the list — dashboard renders "—" gracefully.
			slog.Warn("environment KPI enrichment failed",
				"tenant_id", uc.TenantID,
				"error", kpiErr.Error(),
			)
		} else {
			for i := range envs {
				if k, ok := kpi[EnvRef{Project: envs[i].Project, Name: envs[i].Name}]; ok {
					envs[i].LastDeploy = k.LastDeploy
					envs[i].LastDeploySha = k.LastDeploySha
				}
			}
		}
	}

	h.addReadyReplicas(ctx, uc.TenantID, envs)
	if err := h.addDeliveryHealth(ctx, uc.TenantID, envs); err != nil {
		slog.Error("failed to read the pause and the components of the environments",
			"tenant_id", uc.TenantID, "error", err.Error())
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	// 2026-06-07 per-project preview model (migration 000028).
	// Response shape when slot lookup is wired:
	//   {environments[], permanent[], previews: [{project_id, ...}, ...]}
	//
	// `environments` is preserved for back-compat (legacy hooks).
	// `permanent` mirrors `environments` today.
	// `previews` is the new field: one entry per project that has had
	// a preview, with the active_pr_number nullable. Empty list when
	// the tenant has never had a preview.
	if h.slotLookup != nil {
		slots, slotErr := h.slotLookup.ListPreviewSlots(ctx, uc.TenantID)
		if slotErr != nil {
			// Best-effort: log but don't fail the list. The dashboard
			// degrades gracefully (no preview rows) when the slot lookup
			// errors.
			slog.Warn("preview slot lookup failed (dashboard preview rows omitted)",
				"tenant_id", uc.TenantID, "error", slotErr.Error())
			slots = []PreviewSlotInfo{}
		}
		// Pull permanent env names from the same envs list.
		permanent := make([]string, 0, len(envs))
		for _, e := range envs {
			permanent = append(permanent, e.Name)
		}
		// Surface ALL slots, even ones with ActivePRNumber == nil —
		// the dashboard renders "No active branch" empty state per
		// project so users see "project X has no preview right now"
		// instead of the project simply disappearing.
		if slots == nil {
			slots = []PreviewSlotInfo{}
		}
		// T2.3 pagination: slice `environments` for legacy consumers;
		// `permanent`+`previews` are categorical lookups (string names +
		// per-project slot info) so they remain unpaginated. `total`
		// carries the unpaginated environment count for dashboard
		// "Showing N of M" affordance.
		// T2.3 pagination.
		envsTotal := len(envs)
		envsLimit, envsOffset := pagination.ParsePaginationParams(r)
		envsFrom, envsTo := pagination.SliceWindow(envsTotal, envsLimit, envsOffset)
		httpio.WriteJSON(w, http.StatusOK, map[string]interface{}{
			"environments": envs[envsFrom:envsTo], // legacy (back-compat) — paginated post-T2.3
			"permanent":    permanent,
			"previews":     slots,
			"total":        envsTotal,
		})
		return
	}

	envsTotal := len(envs)
	envsLimit, envsOffset := pagination.ParsePaginationParams(r)
	envsFrom, envsTo := pagination.SliceWindow(envsTotal, envsLimit, envsOffset)
	httpio.WriteJSON(w, http.StatusOK, map[string]interface{}{
		"environments": envs[envsFrom:envsTo],
		"total":        envsTotal,
	})
}

// Create handles POST /api/v1/environments.
// Creates a new environment for the authenticated tenant.
func (h *EnvironmentHandler) Create(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	var req createEnvironmentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidRequest)
		return
	}

	// Validate name format (RFC 1123: lowercase alphanumeric + hyphens, no leading hyphen)
	if err := validation.ValidateEnvironmentName(req.Name); err != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidName.Wrap(err.Error()))
		return
	}

	// M2 v1.2 T4.1 + EC-8: reserved names are blocked tenant-wide,
	// regardless of project. Only the legacy production-bootstrap path
	// (no project, no API request) creates a `production` env. The user
	// cannot create (web, production) — surprise prevention.
	if pkgdomain.ReservedEnvironmentName(req.Name) {
		// Not ErrInvalidName.Wrap: that appends the RFC 1123 rule, which this name meets (#1867).
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewLoopRuntimeError(loopruntimeerrors.ErrInvalidName.Code,
			fmt.Sprintf("environment name %q is reserved and cannot be used", req.Name)))
		return
	}
	// #1423: preview-pr-<n> is the identity of a PR preview.
	if err := validation.ValidatePermanentEnvironmentName(req.Name); err != nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidName.Wrap(err.Error()))
		return
	}

	// M2 v1.2 T4.1 — `project` is REQUIRED.
	if req.Project == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("project is required: pass the project slug (not the project UUID) in the request body"))
		return
	}

	// B-059: declare the resource id for the audit row (was body-snooped
	// from the `project` key).
	auditctx.SetResourceID(ctx, req.Project)

	// M2 v1.2 T4.1 EC-1 — cross-tenant project gate (SEPA-CRITICAL).
	// Even when project field is set, it MUST belong to the caller's
	// tenant. Without this, a user of tenant A could pass a project
	// slug owned by tenant B and create an Environment that would land
	// in B's namespace. The lookup query MUST include `tenant_id = $1`.
	//
	// Nil projectStore → test fixtures and no-database boots, where there is
	// no projects table to check against; the gate is skipped there.
	if h.projectStore != nil {
		exists, perr := h.projectStore.ProjectExistsForTenant(ctx, uc.TenantID, req.Project)
		if perr != nil {
			slog.Error("failed to validate project",
				"tenant_id", uc.TenantID,
				"project", req.Project,
				"error", perr.Error(),
			)
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
			return
		}
		if !exists {
			// 404 (not 403) — matches the existence-leak-prevention
			// pattern already established for cross-tenant DELETE flows.
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewLoopRuntimeError(
				"PROJECT_NOT_FOUND",
				fmt.Sprintf("project %q not found in your account", req.Project)))
			return
		}
	}

	// getloopscale/loop-runtime#434: the namespace loop-runtime-<tenant>-<project>-<env> is
	// capped at 63 characters, so how long the name may be depends on the tenant and the
	// project. Refused here, before the GitOps path or the Tenant CR is touched; AddEnvironment
	// used to refuse it after that and the route answered 500.
	if longest := naming.MaxEnvNameLength(uc.TenantID, req.Project); len(req.Name) > longest {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInvalidName.Wrap(envNameTooLongMessage(req.Name, req.Project, longest)))
		return
	}

	// The path goes first: adding the environment creates its Argo CD
	// Application, and an Application that reads a missing directory stays in
	// ComparisonError until the next reconciliation, minutes later. A path that
	// cannot be written is logged and does not refuse the environment, because
	// the first release writes the directory.
	if h.gitopsPaths != nil {
		if err := h.gitopsPaths.EnsureEnvironmentPath(ctx, uc.TenantID, req.Project, req.Name); err != nil {
			slog.Error("the GitOps path of a new environment could not be prepared",
				"tenant_id", uc.TenantID,
				"project", req.Project,
				"environment", req.Name,
				"error", err.Error(),
			)
		}
	}

	created, err := h.createEnvironment(ctx, uc.TenantID, req.Project, req.Name)
	if err != nil {
		// M2 v1.2 T4.1 EC-5 — duplicate (project, name) tuple MUST
		// surface as 409 CONFLICT, not 201 silent. The user needs to
		// know whether they actually created the env or it already
		// existed (concurrent dev clients, retry on 5xx flake, etc).
		if errors.Is(err, ports.ErrEnvironmentExists) {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewLoopRuntimeError(
				"ENV_ALREADY_EXISTS",
				fmt.Sprintf("environment %q already exists in project %q", req.Name, req.Project)))
			return
		}
		slog.Error("failed to create environment",
			"tenant_id", uc.TenantID,
			"project", req.Project,
			"environment", req.Name,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	body := map[string]interface{}{
		"name":    req.Name,
		"project": req.Project,
		"status":  "active",
	}
	if created.UID != "" {
		body["id"] = created.UID
	}
	if created.CellID != "" {
		body["cell_id"] = created.CellID
	}
	httpio.WriteJSON(w, http.StatusCreated, body)
}

func (h *EnvironmentHandler) createEnvironment(ctx context.Context, tenantID, project, envName string) (ports.CreatedEnvironment, error) {
	if h.creator != nil {
		return h.creator.CreateEnvironment(ctx, tenantID, project, envName)
	}
	return ports.CreatedEnvironment{}, h.envMgr.AddEnvironment(ctx, tenantID, project, envName)
}

// Get handles GET /api/v1/environments/{name}.
// Returns detail for a single environment.
func (h *EnvironmentHandler) Get(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	name := chi.URLParam(r, "name")
	if name == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("environment name is required"))
		return
	}

	// M2 v1.2 T4.3 — `?project=` is optional. When set, the lookup
	// targets the (name, project) tuple. When empty, the legacy
	// project-agnostic lookup preserves backward compat (production
	// legacy entry resolves; first-match wins for tenant-wide queries).
	project := r.URL.Query().Get("project")
	detail, err := h.envMgr.GetEnvironmentDetail(ctx, uc.TenantID, project, name)
	if err != nil {
		// Issue #139 — an ambiguous project-less lookup is a CALLER problem,
		// not a server fault: the same env name exists in several projects and
		// none was named. Collapsing it into a 500 would tell the operator
		// nothing and page whoever owns the API. Answer 400 with the candidate
		// projects so the next command can succeed.
		var amb *ports.ErrAmbiguousEnvironment
		if errors.As(err, &amb) {
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewLoopRuntimeError(
				"ENVIRONMENT_AMBIGUOUS",
				fmt.Sprintf("environment '%s' exists in more than one project (%s); specify the project",
					name, strings.Join(amb.Projects, ", "))))
			return
		}
		slog.Error("failed to get environment detail",
			"tenant_id", uc.TenantID,
			"environment", name,
			"error", err.Error(),
		)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if detail == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewEnvironmentNotFound(name))
		return
	}
	if h.emptiness != nil {
		empty, err := h.emptiness.EnvironmentEmpty(ctx, uc.TenantID, project, name)
		if err != nil {
			slog.Error("failed to read whether the environment is empty",
				"tenant_id", uc.TenantID, "project", project, "environment", name, "error", err.Error())
			httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
			return
		}
		if empty {
			detail.Status = EnvironmentStatusEmpty
		}
	}

	httpio.WriteJSON(w, http.StatusOK, detail)
}

// Delete handles DELETE /api/v1/environments/{name}.
// Removes an environment. Refuses to delete "production".
func (h *EnvironmentHandler) Delete(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	uc := auth.GetUserContext(ctx)
	if uc == nil {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrUnauthorized)
		return
	}

	name := chi.URLParam(r, "name")
	if name == "" {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrMissingField.Wrap("environment name is required"))
		return
	}

	// Protect production environment from deletion
	if name == pkgdomain.DefaultPermanentEnv {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrForbidden.Wrap("the production environment cannot be deleted"))
		return
	}

	if h.deletions == nil {
		slog.ErrorContext(ctx, "environment delete called but the deletion scheduler is not configured")
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}

	// An environment belongs to a project (M2 v1.2, ADR D3). loopscale 0.6.2 and older send
	// no ?project= without --project; the project is resolved when one project has the name.
	project := r.URL.Query().Get("project")
	if project == "" {
		resolved, rerr := h.projectOfEnvironment(ctx, uc.TenantID, name)
		if rerr != nil {
			httpio.WriteLoopRuntimeError(w, rerr)
			return
		}
		project = resolved
	}

	// A repeated DELETE answers the deletion already running, also after the environment
	// has left the tenant's list.
	running, err := h.deletions.ActiveEnvironment(ctx, uc.TenantID, project, name)
	if err != nil {
		slog.ErrorContext(ctx, "environment delete: read the running deletion", "project", project, "environment", name, "error", err)
		httpio.WriteLoopRuntimeError(w, errEnvironmentDeletionNotRecorded)
		return
	}
	if running != nil {
		writeDeletion(w, *running)
		return
	}

	// AUDIT-12: an environment that is not there is 404, not a deletion that removes nothing.
	envs, err := h.envMgr.ListEnvironments(ctx, uc.TenantID)
	if err != nil {
		slog.ErrorContext(ctx, "environment delete: list the environments", "error", err)
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.ErrInternalError)
		return
	}
	if !slices.ContainsFunc(envs, func(e EnvironmentEntry) bool { return e.Project == project && e.Name == name }) {
		httpio.WriteLoopRuntimeError(w, loopruntimeerrors.NewEnvironmentNotFound(name))
		return
	}

	// The same operation as DELETE /api/v1/projects/{name}/environments/{env} (#1031): the
	// project-deletion worker stops the environment's deploys, removes it from the tenant
	// and removes its GitOps path, retrying until it is done.
	deletion, err := h.deletions.ScheduleEnvironment(ctx, ports.ProjectDeletionRequest{
		TenantID:      uc.TenantID,
		ProjectName:   project,
		Environment:   name,
		RequestedBy:   uc.UserID,
		CorrelationID: correlation.Read(r),
	})
	if err != nil {
		var lrErr *loopruntimeerrors.LoopRuntimeError
		if errors.As(err, &lrErr) {
			httpio.WriteLoopRuntimeError(w, lrErr)
			return
		}
		slog.ErrorContext(ctx, "environment delete: record the deletion", "project", project, "environment", name, "error", err)
		httpio.WriteLoopRuntimeError(w, errEnvironmentDeletionNotRecorded)
		return
	}
	writeDeletion(w, deletion)
}

// projectOfEnvironment finds the one project with an environment of that name, for a
// DELETE without ?project= (#1031): ENVIRONMENT_NOT_FOUND when none has it, and
// ENVIRONMENT_AMBIGUOUS (400, as GET answers) naming the projects when several do. Each such request is
// counted in loop_runtime_environment_delete_without_project_total.
func (h *EnvironmentHandler) projectOfEnvironment(ctx context.Context, tenantID, name string) (string, *loopruntimeerrors.LoopRuntimeError) {
	envs, err := h.envMgr.ListEnvironments(ctx, tenantID)
	if err != nil {
		slog.ErrorContext(ctx, "environment delete: list the environments", "error", err)
		return "", loopruntimeerrors.ErrInternalError
	}
	var projects []string
	for _, e := range envs {
		if e.Name == name && e.Project != "" {
			projects = append(projects, e.Project)
		}
	}
	slices.Sort(projects)
	switch len(projects) {
	case 0:
		metrics.EnvironmentDeleteWithoutProject.WithLabelValues("not_found").Inc()
		return "", loopruntimeerrors.NewEnvironmentNotFound(name)
	case 1:
		metrics.EnvironmentDeleteWithoutProject.WithLabelValues("resolved").Inc()
		return projects[0], nil
	default:
		metrics.EnvironmentDeleteWithoutProject.WithLabelValues("ambiguous").Inc()
		// The code and status GET answers for the same ambiguity (#139).
		return "", loopruntimeerrors.NewLoopRuntimeError("ENVIRONMENT_AMBIGUOUS",
			fmt.Sprintf("environment '%s' exists in more than one project (%s); name the project with --project <name> (?project= in the API)",
				name, strings.Join(projects, ", ")))
	}
}

// writeDeletion answers 202 with the deletion and its status URL, as the project routes do.
func writeDeletion(w http.ResponseWriter, deletion ports.ProjectDeletion) {
	status := deletion.Status()
	w.Header().Set("Location", status.StatusURL)
	httpio.WriteJSON(w, http.StatusAccepted, status)
}

// errEnvironmentDeletionNotRecorded is what a DELETE answers when the deletion could not be
// recorded: nothing was deleted, and the same DELETE can be sent again.
var errEnvironmentDeletionNotRecorded = loopruntimeerrors.ErrPlatformDegraded.Wrap(
	"the environment delete could not be recorded; nothing was deleted, send the same request again")

// envNameTooLongMessage tells the caller how long an environment name may be in this
// project, or that the project name leaves no room for one.
func envNameTooLongMessage(name, project string, longest int) string {
	if longest < 1 {
		return fmt.Sprintf("project %q leaves no room for an environment name: the namespace "+
			"loop-runtime-<tenant>-<project>-<environment> may have at most %d characters",
			project, naming.MaxKubernetesNameLength)
	}
	return fmt.Sprintf("environment name %q has %d characters; in project %q it may have at most %d characters, "+
		"because the namespace loop-runtime-<tenant>-<project>-<environment> may have at most %d",
		name, len(name), project, longest, naming.MaxKubernetesNameLength)
}
