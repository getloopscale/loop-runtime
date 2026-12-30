// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package cellapi

import "slices"

// ingressEntryPoints are the Traefik entry points a tenant IngressRoute may name: the
// public HTTP and HTTPS ones. Traefik attaches an IngressRoute that names none to every entry
// point it has, so the renderer names them on every route, and the cell refuses a route that
// names none or any other (ParseSnapshot, and the cell delivery admission policy, which reads
// the same list from cellDelivery.ingressEntryPoints of the admission policies chart; a test
// holds the two equal). A new entry point is added here and in that value.
var ingressEntryPoints = []string{"web", "websecure"}

// IngressEntryPoints returns the entry points every tenant IngressRoute names, in the order
// the renderer writes them.
func IngressEntryPoints() []string { return slices.Clone(ingressEntryPoints) }

// IsIngressEntryPoint says whether a tenant IngressRoute may name the entry point.
func IsIngressEntryPoint(name string) bool { return slices.Contains(ingressEntryPoints, name) }

// PreviewEntryPoint is the router's private entry point, on the loopback of each Traefik pod,
// which only a port forward reaches (#1967). The cell derives a twin of a stable route there
// for a candidate instance, and its prober asks the candidate through it before the stable
// route switches. No snapshot route names it: it is not an IngressEntryPoints entry, so the
// snapshot check refuses it.
const PreviewEntryPoint = "preview"

// InstanceHeader is the request header a preview twin's route matches on, with the instance
// ID of the candidate it leads to.
const InstanceHeader = "X-Loopscale-Instance"
