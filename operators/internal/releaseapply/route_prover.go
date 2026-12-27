// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// RouteServing asks the cell's routers whether they serve a route from the instance it leads
// to (routes.Prober.Serves).
type RouteServing interface {
	Serves(ctx context.Context, route routes.Served) error
}

// RouterProver is the route prover of B27 in a cell: a server's route is proven once every
// router of the cell answers every host of it from the server's own instance, as the
// instance's revision Middleware names it. It proves only the instance the routes lead to:
// for a component with no Served, nothing it could ask would be an answer of this instance.
type RouterProver struct {
	Routers RouteServing
}

// Prove returns the proof of c's route for exp, or an error that wraps ErrRouteNotProven
// while the routers do not serve it from c's instance yet.
func (p RouterProver) Prove(ctx context.Context, c Component, exp health.Expectation) (health.RouteProof, error) {
	if c.Served == nil {
		return health.RouteProof{}, fmt.Errorf("%w: %s", ErrRouteNotProven, c.Unserved)
	}
	err := p.Routers.Serves(ctx, *c.Served)
	switch {
	// The probe takes a refusal of the API server for a route not served yet: a refusal never
	// goes away by waiting, and the operator is told so.
	case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
		return health.RouteProof{}, fmt.Errorf("the routers of component %s cannot be asked: %w", c.Name, err)
	case errors.Is(err, routes.ErrNotConverged):
		return health.RouteProof{}, fmt.Errorf("%w: %w", ErrRouteNotProven, err)
	case err != nil:
		return health.RouteProof{}, fmt.Errorf("probe the routes of component %s: %w", c.Name, err)
	}
	return health.RouteProof{Release: exp.Release, Component: exp.Component, DeploymentUID: exp.DeploymentUID,
		ServiceUID: exp.ServiceUID, RouteDigest: exp.RouteDigest}, nil
}
