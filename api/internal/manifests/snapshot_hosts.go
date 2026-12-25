// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
)

// routeHost is the host of a route match the renderer writes: Host(`<host>`).
var routeHost = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// SnapshotRouteHosts returns the platform hosts a snapshot routes, sorted and each once: the
// hosts of the IngressRoutes under its routes roots. A custom domain's IngressRoute hangs
// from a domain root and is left out; whether a custom domain is served is the domain
// store's to say. A snapshot of another schema version is refused.
func SnapshotRouteHosts(b []byte) ([]string, error) {
	var s snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSnapshotInvalid, err)
	}
	if s.SchemaVersion != SnapshotSchemaVersion {
		return nil, fmt.Errorf("%w: schema version %d, want %d", ErrSnapshotInvalid, s.SchemaVersion, SnapshotSchemaVersion)
	}
	routes := map[string]bool{}
	for _, r := range s.Roots {
		if r.Unit == snapshotUnitRoutes {
			routes[r.Name] = true
		}
	}
	var hosts []string
	for _, o := range s.Objects {
		if !routes[o.Root] || o.Manifest["kind"] != "IngressRoute" {
			continue
		}
		spec, _ := o.Manifest["spec"].(map[string]any)
		list, _ := spec["routes"].([]any)
		for _, item := range list {
			route, _ := item.(map[string]any)
			match, _ := route["match"].(string)
			for _, m := range routeHost.FindAllStringSubmatch(match, -1) {
				if !slices.Contains(hosts, m[1]) {
					hosts = append(hosts, m[1])
				}
			}
		}
	}
	slices.Sort(hosts)
	return hosts, nil
}
