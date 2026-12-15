// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package placement

import "context"

// edgeCanaryLabel is the host label of a cell's canary, in front of the cell id. The chart
// that installs the canary (infra/helm/edge-canary) and the probe use the same label.
const edgeCanaryLabel = "edge-canary-"

// CanaryRoutes is the route source of the edge canaries: one small web server per cell,
// which the platform probes from outside through the path a tenant app's visitors take
// (#557). A canary belongs to no tenant, so it is in no usage or billing figure.
type CanaryRoutes struct {
	Cells          []string
	InternalDomain string
}

// ListEdgeRoutes returns one route per cell.
func (c CanaryRoutes) ListEdgeRoutes(context.Context) ([]EdgeRoute, error) {
	routes := make([]EdgeRoute, 0, len(c.Cells))
	for _, cell := range c.Cells {
		routes = append(routes, EdgeRoute{Hostname: edgeCanaryLabel + cell + "." + c.InternalDomain, CellID: cell})
	}
	return routes, nil
}
