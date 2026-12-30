// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"strings"
	"testing"
)

// LoopTrace serves its OpenAPI document at /openapi.json and its capability index at /v1,
// outside the /v1/* the lens route rewrites to. A customer behind the console reaches them
// as /v1/lens/openapi.json and /v1/lens/, after the same forward-auth as every other lens
// call; the rest of /v1/lens/* still reaches LoopTrace as /v1/* (getloopscale/loop-console#974).
func TestEdgeRoutesLensDiscoveryToWhereLoopTraceServesIt(t *testing.T) {
	for _, env := range []string{"staging", prodHost} {
		out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "public-routes",
			"infra/helm/public-routes", environmentOutputs(env)...)
		for path, want := range map[string]string{
			"/v1/lens/openapi.json":  "/openapi.json",
			"/v1/lens/":              "/v1",
			"/v1/lens/datasets":      "/v1/datasets",
			"/v1/lens/v1/version":    "/v1/v1/version",
			"/v1/lens/openapi.jsonx": "/v1/openapi.jsonx",
		} {
			got, auth := edgeUpstreamPath(t, out, path)
			if got != want {
				t.Errorf("%s: %s reaches the service as %q, want %q", env, path, got, want)
			}
			prefix := strings.SplitN(strings.TrimPrefix(path, "/v1/"), "/", 2)[0]
			if auth != "data-plane-"+prefix+"-auth" {
				t.Errorf("%s: %s is authorized by %q before its rewrite, want data-plane-%s-auth", env, path, auth, prefix)
			}
		}
	}
}

var edgeRule = regexp.MustCompile("^Host\\(`[^`]+`\\) && (PathPrefix|Path)\\(`([^`]+)`\\)$")

// edgeUpstreamPath plays Traefik over public-data-plane: the route of highest priority that
// matches path, then its path middlewares in order. It returns the path the service gets and
// the forward-auth middleware that runs before the rewrite ("" when none does).
func edgeUpstreamPath(t *testing.T, out, path string) (string, string) {
	t.Helper()
	ir := renderedObject(t, out, "IngressRoute", "public-data-plane")
	if ir == nil {
		t.Fatal("public-routes renders no IngressRoute public-data-plane")
	}
	var best map[string]any
	bestPriority := -1
	for _, r := range dig(ir, "spec", "routes").([]any) {
		route := r.(map[string]any)
		m := edgeRule.FindStringSubmatch(route["match"].(string))
		if m == nil {
			t.Fatalf("route match %q is not Host && Path or PathPrefix", route["match"])
		}
		if (m[1] == "Path" && path != m[2]) || (m[1] == "PathPrefix" && !strings.HasPrefix(path, m[2])) {
			continue
		}
		p, _ := route["priority"].(int)
		if p == bestPriority {
			t.Fatalf("%s matches two routes of priority %d", path, p)
		}
		if p > bestPriority {
			best, bestPriority = route, p
		}
	}
	if best == nil {
		t.Fatalf("no public-data-plane route matches %s", path)
	}
	auth, rewritten := "", false
	for _, m := range best["middlewares"].([]any) {
		name := m.(map[string]any)["name"].(string)
		mw := renderedObject(t, out, "Middleware", name)
		if mw == nil {
			continue // rate-limit and body-limit come from other releases
		}
		switch {
		case dig(mw, "spec", "forwardAuth") != nil:
			if !rewritten {
				auth = name
			}
		case dig(mw, "spec", "replacePath") != nil:
			path, rewritten = dig(mw, "spec", "replacePath", "path").(string), true
		case dig(mw, "spec", "replacePathRegex") != nil:
			re := regexp.MustCompile(dig(mw, "spec", "replacePathRegex", "regex").(string))
			repl := dig(mw, "spec", "replacePathRegex", "replacement").(string)
			path, rewritten = re.ReplaceAllString(path, repl), true
		}
	}
	return path, auth
}
