// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// loop-runtime-api's admin routes (/api/v1/admin/*) move tenants between cells, evict them and
// inspect releases. Staging and preprod turn them on for the validation (#1002), which calls
// them through a port-forward to the API's Service. No public route may carry an admin path
// to the API, whether straight to its Service or through loop-console's /engine proxy.

// adminPaths are requests to the admin routes, as a client would send them to each host.
var adminPaths = []string{
	"/api/v1/admin/tenants/pin",
	"/api/v1/admin/tenants/evict",
	"/api/v1/admin/releases/rel-1/inspect",
	"/api/v1/admin/tenants/tn-x/builds/bld-1/logs",
	"/engine/api/v1/admin/tenants/pin",
	"/engine/api/v1/admin/tenants/evict",
	"/engine/api/v1/admin/releases/rel-1/inspect",
	"/engine/api/v1/admin/tenants/tn-x/builds/bld-1/logs",
}

// apiReachingServices are the Services a public request reaches the API through: the API
// itself, and loop-console, whose /engine/* proxy forwards to it.
var apiReachingServices = map[string]bool{"loop-runtime-api": true, "loop-console": true}

// publicRouteReleases are the releases of core.helmfile that render public IngressRoutes, with
// the directory of their chart.
var publicRouteReleases = map[string]string{
	"loop-runtime-api": "charts/loop-runtime-api",
	"loop-console":     "charts/loop-console",
	"public-routes":    "infra/helm/public-routes",
}

func TestNoPublicRouteCarriesAnAdminPathToTheAPI(t *testing.T) {
	for env, outputs := range adminAPIEnvironments {
		t.Run(env, func(t *testing.T) {
			routes := 0
			// What still reaches the API, so the denial does not take more than the admin paths.
			reached := map[string]bool{}
			still := map[string]string{
				"api." + env + ".getloopscale.com/api/v1/projects":          "loop-runtime-api",
				"cloud." + env + ".getloopscale.com/engine/api/v1/projects": "loop-console",
				"app." + env + ".getloopscale.com/engine/api/v1/projects":   "loop-console",
			}
			for release, chart := range publicRouteReleases {
				rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, release, chart, outputs...)
				for _, ir := range renderedObjectsOfKind(t, rendered, "IngressRoute") {
					list, _ := dig(ir, "spec", "routes").([]any)
					for _, r := range list {
						match, _ := dig(r, "match").(string)
						services, _ := dig(r, "services").([]any)
						for _, s := range services {
							service, _ := dig(s, "name").(string)
							if !apiReachingServices[service] {
								continue
							}
							routes++
							for target, want := range still {
								host, path, _ := strings.Cut(target, "/")
								if ok, _ := traefikMatches(match, host, "/"+path); ok && service == want {
									reached[target] = true
								}
							}
							for _, host := range matchHosts(match) {
								for _, path := range adminPaths {
									ok, err := traefikMatches(match, host, path)
									if err != nil {
										t.Fatalf("%s %s: %v", release, match, err)
									}
									if ok {
										t.Errorf("%s: IngressRoute %v sends https://%s%s to %s (match %s)", release, dig(ir, "metadata", "name"), host, path, service, match)
									}
								}
							}
						}
					}
				}
			}
			// Without a route to the API or the console the test would prove nothing.
			if routes == 0 {
				t.Fatal("no public route to loop-runtime-api or loop-console was rendered")
			}
			for target, want := range still {
				if !reached[target] {
					t.Errorf("no public route sends https://%s to %s any more", target, want)
				}
			}
		})
	}
}

// The evaluator (traefikRuleMatches) must tell an admin path apart from the rest, or the test above passes on
// a matcher it misreads.
func TestTraefikMatcherEvaluation(t *testing.T) {
	cases := []struct {
		match, host, path string
		want              bool
	}{
		{"Host(`a`)", "a", "/api/v1/admin/x", true},
		{"Host(`a`) && !PathPrefix(`/api/v1/admin`)", "a", "/api/v1/admin/x", false},
		{"Host(`a`) && !PathPrefix(`/api/v1/admin`)", "a", "/api/v1/projects", true},
		{"(Host(`a`) || Host(`b`)) && PathRegexp(`/(stream|timeline)$`)", "b", "/x/stream", true},
		{"(Host(`a`) || Host(`b`)) && PathRegexp(`/(stream|timeline)$`)", "b", "/api/v1/admin/x", false},
		{"Host(`a`) && (PathPrefix(`/v1/`) || PathPrefix(`/engine/`)) && !PathPrefix(`/engine/api/v1/admin`)", "a", "/engine/api/v1/admin/x", false},
		{"Host(`a`) && (PathPrefix(`/v1/`) || PathPrefix(`/engine/`))", "a", "/engine/api/v1/admin/x", true},
		{"Host(`a`) && Path(`/api/v1/webhooks/github`)", "a", "/api/v1/admin/x", false},
		{"Host(`a`)", "b", "/", false},
	}
	for _, c := range cases {
		got, err := traefikMatches(c.match, c.host, c.path)
		if err != nil || got != c.want {
			t.Errorf("%s on %s%s = %v, %v; want %v", c.match, c.host, c.path, got, err, c.want)
		}
	}
}

var hostLiteral = regexp.MustCompile("Host\\(`([^`]+)`\\)")

// matchHosts are the hosts a Traefik matcher names.
func matchHosts(match string) []string {
	var hosts []string
	for _, m := range hostLiteral.FindAllStringSubmatch(match, -1) {
		hosts = append(hosts, m[1])
	}
	return hosts
}

// traefikMatches evaluates a rule for a POST, the method of the admin routes that change state.
func traefikMatches(rule, host, path string) (bool, error) {
	return traefikRuleMatches(rule, host, http.MethodPost, path)
}
