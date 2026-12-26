// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package tenantprovisioning creates customer tenants. The console calls it at signup and
// when an account creates a team, so that every tenant gets the cell the placement engine
// picks. Before it, the console inserted tenants itself and every one of them took the
// column default, cell-0 (#980).
//
// The cell is picked, and the tenant, its owner and the account's subscription are
// written, in one transaction under the placement lock. That lock serialises every tenant
// creation of the platform, so the checks the request asks for (the owner has no team yet,
// the account is under its tenant limit) cannot race with another creation.
//
// Once that transaction committed, the tenant's Tenant CR is created on the same cell, so
// the tenant exists in the cluster from signup and an admin can pin it to another cell
// before its first project: the pin patches that CR. Before, the CR was born with the
// first project, and a pin in between found nothing to patch.
package tenantprovisioning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"

	"github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/plantier"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/workloadauth"
	pkgdomain "github.com/getloopscale/loop-runtime/pkg/domain"
)

// Route is where the console creates a tenant.
const Route = "/internal/v1/tenants"

// maxRequestBytes bounds the request body.
const maxRequestBytes = 16 << 10

// Request is one tenant to create. TenantID is chosen by the caller, so a retried request
// names the tenant it already created and gets it back instead of a second one.
type Request struct {
	TenantID    string `json:"tenant_id"`
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	OwnerID     string `json:"owner_id"`
	AccountID   string `json:"account_id"`
	// FirstTeamOfOwner is signup: when the owner already belongs to a tenant, that tenant is
	// answered and none is created.
	FirstTeamOfOwner bool `json:"first_team_of_owner"`
	// AccountTenantLimit, when set, refuses the request once the account has that many
	// tenants (the `tenants` limit of its plan).
	AccountTenantLimit *int `json:"account_tenant_limit"`
	// SubscriptionPlan, when set, gives the account a subscription on that plan if it has
	// none.
	SubscriptionPlan string `json:"subscription_plan"`
}

// Tenant is the tenant the request resolved to. Role is the owner's role in it, which is
// not "owner" when FirstTeamOfOwner answered a team the user was invited to.
type Tenant struct {
	TenantID  string `json:"tenant_id"`
	Slug      string `json:"slug"`
	AccountID string `json:"account_id"`
	CellID    string `json:"cell_id"`
	Role      string `json:"role"`
	Created   bool   `json:"created"`
}

// LimitError refuses a tenant past the account's limit.
type LimitError struct {
	Limit   int
	Current int
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("tenant provisioning: the account has %d tenants and its limit is %d", e.Current, e.Limit)
}

var (
	// ErrTenantIDTaken is a tenant id another owner holds.
	ErrTenantIDTaken = errors.New("tenant provisioning: the tenant id belongs to another owner")
	// ErrSlugTaken is a slug that is taken even with the tenant id's suffix.
	ErrSlugTaken = errors.New("tenant provisioning: the slug is taken")
)

// Store writes the tenant inside the placement transaction, which ctx carries.
type Store interface {
	Provision(ctx context.Context, cellID string, req Request) (Tenant, error)
}

// Placement picks the cell and runs fn in the same serialised transaction
// (placement.RoundRobinEngine.AssignAndExecute).
type Placement interface {
	AssignAndExecute(ctx context.Context, fn func(ctx context.Context, cellID string) error) error
}

// Handler serves Route.
type Handler struct {
	store       Store
	placement   Placement
	tenantCRs   ports.TenantCRManager
	plans       pkgdomain.PlanTierStore
	unavailable func(error) bool
	logger      *slog.Logger
}

// NewHandler builds the handler over a cross-tenant store, the placement engine and the
// Tenant CR manager the project routes use. plans gives the plan the CR is created with,
// read as a project create reads it (plantier.Resolve). unavailable reports a placement
// failure the caller may retry (placement.IsUnavailable: the lock is busy, or no cell can
// take a tenant); this package cannot import placement, which imports the store.
func NewHandler(store Store, placement Placement, tenantCRs ports.TenantCRManager, plans pkgdomain.PlanTierStore,
	unavailable func(error) bool, logger *slog.Logger) *Handler {
	return &Handler{store: store, placement: placement, tenantCRs: tenantCRs, plans: plans, unavailable: unavailable, logger: logger}
}

var (
	tenantIDPattern = regexp.MustCompile(`^tn-[a-z0-9]([a-z0-9-]{0,58}[a-z0-9])?$`)
	slugPattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,58}[a-z0-9])?$`)
	planPattern     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
)

// validate refuses a request the store must never see.
func (r Request) validate() error {
	switch {
	case !tenantIDPattern.MatchString(r.TenantID):
		return errors.New("tenant_id must be tn- followed by lower case letters, digits and hyphens, at most 63 characters")
	case !slugPattern.MatchString(r.Slug):
		return errors.New("slug must be lower case letters, digits and hyphens, at most 60 characters")
	case r.DisplayName == "" || len(r.DisplayName) > 200:
		return errors.New("display_name is required, at most 200 characters")
	case r.OwnerID == "":
		return errors.New("owner_id is required")
	case r.AccountID == "":
		return errors.New("account_id is required")
	case r.AccountTenantLimit != nil && *r.AccountTenantLimit < 0:
		return errors.New("account_tenant_limit must not be negative")
	case r.SubscriptionPlan != "" && !planPattern.MatchString(r.SubscriptionPlan):
		return errors.New("subscription_plan is not a plan name")
	}
	return nil
}

// ServeHTTP creates the tenant: 201 with the tenant when it was created, 200 when the
// request resolved to a tenant that already existed.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req Request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		httpio.WriteCodeErrorJSON(w, http.StatusBadRequest, "invalid_request", "the body is not a tenant request: "+err.Error())
		return
	}
	if err := req.validate(); err != nil {
		httpio.WriteCodeErrorJSON(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	var tenant Tenant
	err := h.placement.AssignAndExecute(r.Context(), func(ctx context.Context, cellID string) error {
		var err error
		tenant, err = h.store.Provision(ctx, cellID, req)
		return err
	})
	if err != nil {
		h.refuse(w, req, err)
		return
	}
	if err := h.ensureTenantCR(r.Context(), tenant); err != nil {
		// The tenant row is committed. The console retries a 503 with the same tenant id,
		// which resolves to this tenant and ensures its CR again.
		h.logger.Error("tenant provisioning: the Tenant CR was not written", "tenant_id", tenant.TenantID,
			"cell_id", tenant.CellID, "error", err)
		httpio.WriteCodeErrorJSON(w, http.StatusServiceUnavailable, "tenant_resource_unavailable",
			"tenant "+tenant.TenantID+" is recorded but its cluster resource could not be written; retry")
		return
	}

	caller, _ := workloadauth.FromContext(r.Context())
	h.logger.Info("tenant provisioning: tenant resolved",
		"tenant_id", tenant.TenantID, "account_id", tenant.AccountID, "cell_id", tenant.CellID,
		"created", tenant.Created, "caller", caller.Username)
	status := http.StatusOK
	if tenant.Created {
		status = http.StatusCreated
	}
	httpio.WriteJSON(w, status, tenant)
}

// ensureTenantCR creates the tenant's Tenant CR on the cell the tenant has, with its plan.
// It runs for a tenant that already existed too: EnsureTenant is idempotent and never moves
// a CR that exists, so a retry creates what a failed attempt left out and changes no cell.
func (h *Handler) ensureTenantCR(ctx context.Context, tenant Tenant) error {
	tier, terr := plantier.Resolve(ctx, h.plans, tenant.TenantID)
	if terr != nil {
		return fmt.Errorf("resolve the plan of %s: %w", tenant.TenantID, terr)
	}
	if err := h.tenantCRs.EnsureTenant(ctx, tenant.TenantID, ports.TenantCRSpec{Plan: tier.String(), CellID: tenant.CellID}); err != nil {
		return fmt.Errorf("ensure the Tenant CR of %s on %s: %w", tenant.TenantID, tenant.CellID, err)
	}
	return nil
}

// refuse maps a failure to its answer. A busy or cell-less placement is 503, which the
// caller may retry with the same tenant id.
func (h *Handler) refuse(w http.ResponseWriter, req Request, err error) {
	var limit *LimitError
	switch {
	case errors.As(err, &limit):
		httpio.WriteJSON(w, http.StatusConflict, map[string]any{
			"code":    "tenant_limit_reached",
			"message": limit.Error(),
			"limit":   limit.Limit,
			"current": limit.Current,
		})
	case errors.Is(err, ErrTenantIDTaken):
		httpio.WriteCodeErrorJSON(w, http.StatusConflict, "tenant_id_taken", "tenant "+req.TenantID+" belongs to another owner")
	case errors.Is(err, ErrSlugTaken):
		httpio.WriteCodeErrorJSON(w, http.StatusConflict, "slug_taken", "slug "+req.Slug+" is taken")
	case h.unavailable != nil && h.unavailable(err):
		h.logger.Warn("tenant provisioning: no cell could take the tenant", "tenant_id", req.TenantID, "error", err)
		httpio.WriteCodeErrorJSON(w, http.StatusServiceUnavailable, "placement_unavailable", "no cell can take a tenant right now; retry")
	default:
		h.logger.Error("tenant provisioning: failed", "tenant_id", req.TenantID, "error", err)
		httpio.WriteCodeErrorJSON(w, http.StatusInternalServerError, "internal_error", "the tenant could not be created")
	}
}
