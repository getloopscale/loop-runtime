// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package server

import (
	"net/http"
	"reflect"

	"github.com/go-chi/chi/v5"

	"github.com/getloopscale/loop-runtime/api/internal/surfaces"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// An install without a delivery plane (LOOP_RUNTIME_DELIVERY_PLANE=none, #1912) has no build
// cluster and no cell. Its accounts, tenants, teams and billing are served as anywhere else.
// Every route of a project, and every route that builds, deploys, scales, routes or reads what
// runs on a cell, stays mounted and answers 409 NO_DELIVERY_PLANE, so a client learns why
// instead of meeting a 404 it would read as a missing route.

// NoDeliveryPlaneCode is the stable code of that refusal (registered in httpio/status_codes.go).
const NoDeliveryPlaneCode = "NO_DELIVERY_PLANE"

// ErrNoDeliveryPlane is the refusal of a route that needs a cell, in an install that has none.
var ErrNoDeliveryPlane = &loopruntimeerrors.LoopRuntimeError{
	Code: NoDeliveryPlaneCode,
	Message: "this install has no delivery plane (LOOP_RUNTIME_DELIVERY_PLANE=none): it has no build " +
		"cluster and no cell, so it keeps no project and cannot build, deploy, scale, route or keep " +
		"secrets for an app",
}

// deliveryRouteFamilies are the families whose routes need a cell. An install without a
// delivery plane mounts deliveryRoutes in their place.
var deliveryRouteFamilies = []protectedRouteFamily{
	registerSourceRoutes,
	// A project is what the platform builds and deploys: creating one writes the Tenant CR on
	// the tenant's cell, and deleting one tears its environments down there.
	registerProjectRoutes,
	registerEventStreamRoutes,
	registerSecretRoutes,
	registerBuildRoutes,
	registerBuildReadRoutes,
	registerProjectReadRoutes,
	registerReleaseRoutes,
	registerEnvironmentRoutes,
	registerDomainRoutes,
	registerRepositoryRoutes,
	registerPreviewRoutes,
}

// isDeliveryRouteFamily reports whether register is one of deliveryRouteFamilies. Functions
// do not compare in Go, so the families compare by their code pointer.
func isDeliveryRouteFamily(register protectedRouteFamily) bool {
	ptr := reflect.ValueOf(register).Pointer()
	for _, family := range deliveryRouteFamilies {
		if reflect.ValueOf(family).Pointer() == ptr {
			return true
		}
	}
	return false
}

// deliverySurfaces are the surfaces those families record.
var deliverySurfaces = []string{
	surfaces.SourceUpload,
	surfaces.Projects,
	surfaces.EventsStream,
	surfaces.Secrets,
	surfaces.Builds,
	surfaces.BuildAttestation,
	surfaces.BuildSBOM,
	surfaces.BuildLogs,
	surfaces.LogStream,
	surfaces.BuildStats,
	surfaces.ProjectStatus,
	surfaces.MetricsProxy,
	surfaces.BuildList,
	surfaces.Scale,
	surfaces.Rollback,
	surfaces.Promote,
	surfaces.AppRemoval,
	surfaces.Pause,
	surfaces.Environments,
	surfaces.Domains,
	surfaces.Repositories,
	surfaces.IntegrationsGitHub,
	surfaces.Previews,
}

// deliveryRoute is one route of deliveryRouteFamilies.
type deliveryRoute struct {
	method  string
	pattern string
}

// deliveryRoutes is every route deliveryRouteFamilies mount with all their dependencies
// (no_delivery_plane_test.go holds the two lists equal).
var deliveryRoutes = []deliveryRoute{
	{http.MethodPost, "/api/v1/source/upload"},
	{http.MethodGet, "/api/v1/projects"},
	{http.MethodGet, "/api/v1/projects/{name}"},
	{http.MethodPost, "/api/v1/projects"},
	{http.MethodDelete, "/api/v1/projects/{name}"},
	{http.MethodDelete, "/api/v1/projects/{name}/environments/{env}"},
	{http.MethodGet, "/api/v1/project-deletions/{id}"},
	{http.MethodGet, "/api/v1/builds/{id}/stream"},
	{http.MethodGet, "/api/v1/projects/{name}/builds/stream"},
	{http.MethodGet, "/api/v1/secrets"},
	{http.MethodPost, "/api/v1/secrets"},
	{http.MethodPost, "/api/v1/secrets/bulk"},
	{http.MethodDelete, "/api/v1/secrets/{name}"},
	{http.MethodGet, "/api/v1/builds/{id}"},
	{http.MethodPost, "/api/v1/builds"},
	{http.MethodPost, "/api/v1/builds/{id}/cancel"},
	{http.MethodGet, "/api/v1/builds/{id}/attestation"},
	{http.MethodGet, "/api/v1/builds/{id}/sbom"},
	{http.MethodGet, "/api/v1/builds/{id}/sbom/{app}/download"},
	{http.MethodGet, "/api/v1/builds/{id}/logs"},
	{http.MethodGet, "/api/v1/builds/{id}/logs/stream"},
	{http.MethodGet, "/api/v1/projects/{name}/logs/stream"},
	{http.MethodGet, "/api/v1/builds/stats"},
	{http.MethodGet, "/api/v1/projects/{name}/status"},
	{http.MethodGet, "/api/v1/projects/{name}/metrics"},
	{http.MethodGet, "/api/v1/projects/{name}/builds"},
	{http.MethodGet, "/api/v1/projects/{name}/build-envs"},
	{http.MethodGet, "/api/v1/deploys/{deployID}/timeline"},
	{http.MethodPost, "/api/v1/projects/{name}/scale"},
	{http.MethodPost, "/api/v1/projects/{name}/rollback"},
	{http.MethodGet, "/api/v1/projects/{name}/rollbacks"},
	{http.MethodPost, "/api/v1/projects/{name}/promote"},
	{http.MethodDelete, "/api/v1/projects/{name}/environments/{env}/apps/{app}"},
	{http.MethodPost, "/api/v1/projects/{name}/pause"},
	{http.MethodPost, "/api/v1/projects/{name}/resume"},
	{http.MethodGet, "/api/v1/environments"},
	{http.MethodGet, "/api/v1/environments/{name}"},
	{http.MethodPost, "/api/v1/environments"},
	{http.MethodDelete, "/api/v1/environments/{name}"},
	{http.MethodGet, "/api/v1/domains"},
	{http.MethodGet, "/api/v1/domains/{domain}"},
	{http.MethodGet, "/api/v1/domains/{domain}/dns-records"},
	{http.MethodPost, "/api/v1/domains"},
	{http.MethodPost, "/api/v1/domains/{domain}/verify"},
	{http.MethodDelete, "/api/v1/domains/{domain}"},
	{http.MethodPost, "/api/v1/projects/{name}/connect"},
	{http.MethodDelete, "/api/v1/projects/{name}/connect"},
	{http.MethodGet, "/api/v1/projects/{name}/connect"},
	{http.MethodGet, "/api/v1/integrations/github/installations/{id}/repositories"},
	{http.MethodGet, "/api/v1/integrations/github/installations"},
	{http.MethodPost, "/api/v1/integrations/github/installations/claim"},
	{http.MethodGet, "/api/v1/projects/{project}/previews"},
	{http.MethodGet, "/api/v1/projects/{project}/previews/{id}"},
	{http.MethodDelete, "/api/v1/projects/{project}/previews/{id}"},
	{http.MethodPost, "/api/v1/projects/{project}/previews"},
}

// registerNoDeliveryPlaneRoutes records every delivery surface as off, with the reason, and
// mounts each delivery route on refuseWithoutDeliveryPlane. A mutation keeps the rate limit
// every mutation has.
func registerNoDeliveryPlaneRoutes(r chi.Router, cfg Config, ch routeChains) {
	for _, name := range deliverySurfaces {
		_ = cfg.Surfaces.Record(name, false,
			"LOOP_RUNTIME_DELIVERY_PLANE=none: this install has no build cluster and no cell, and its "+
				"routes answer 409 "+NoDeliveryPlaneCode)
	}
	refuse := http.HandlerFunc(refuseWithoutDeliveryPlane)
	for _, route := range deliveryRoutes {
		if route.method == http.MethodGet {
			r.Method(route.method, route.pattern, refuse)
			continue
		}
		r.With(ch.limited()...).Method(route.method, route.pattern, refuse)
	}
}

func refuseWithoutDeliveryPlane(w http.ResponseWriter, r *http.Request) {
	errorshttp.WriteJSON(w, r, ErrNoDeliveryPlane)
}
