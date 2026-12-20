// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// Hydra answers dynamic client registration with empty members (client_uri "",
// contacts null; ory/hydra#4050) that MCP clients such as Claude Code refuse, and it lets a
// client rewrite itself with any metadata through its registration_client_uri,
// /oauth2/register/<id> (RFC 7592). loop-console answers registration in Hydra's place,
// enforces the registration rules (getloopscale/loop-console#804, #806) and refuses the
// update (getloopscale/loop-console#839). So every method on /oauth2/register and every path
// under it must reach the console: a request that falls through to the Hydra route skips
// the rules.
func TestClientRegistrationOnTheAuthHostGoesToTheConsole(t *testing.T) {
	values := writeValues(t, `
identity:
  enabled: true
  host: auth.example.test
console:
  enabled: true
  host: app.example.test
`)
	identity := publicIdentityRoutes(t, renderChart(t, uniqueChart(t, "public-routes"), "public-routes", nil, values))

	for _, tc := range []struct {
		method, path, service string
	}{
		{http.MethodPost, "/oauth2/register", "loop-console"},
		{http.MethodGet, "/oauth2/register", "loop-console"},
		{http.MethodPut, "/oauth2/register", "loop-console"},
		{http.MethodGet, "/oauth2/register/c-1", "loop-console"},
		{http.MethodPut, "/oauth2/register/c-1", "loop-console"},
		{http.MethodPatch, "/oauth2/register/c-1", "loop-console"},
		{http.MethodDelete, "/oauth2/register/c-1", "loop-console"},
		{http.MethodPost, "/oauth2/register/c-1", "loop-console"},
		{http.MethodOptions, "/oauth2/register/c-1", "loop-console"},
		{http.MethodPut, "/oauth2/register/c-1/extra", "loop-console"},
		// The rest of Hydra's public API stays on Hydra.
		{http.MethodPost, "/oauth2/token", "ory-hydra-public"},
		{http.MethodGet, "/oauth2/auth", "ory-hydra-public"},
		{http.MethodPost, "/oauth2/revoke", "ory-hydra-public"},
		{http.MethodGet, "/oauth2/registered", "ory-hydra-public"},
		{http.MethodGet, "/.well-known/openid-configuration", "ory-hydra-public"},
	} {
		route := routeFor(t, identity, "auth.example.test", tc.method, tc.path)
		if route == nil {
			t.Errorf("%s %s: no route matches", tc.method, tc.path)
			continue
		}
		if len(route.Services) != 1 || route.Services[0].Name != tc.service {
			t.Errorf("%s %s goes to %+v (route %q), want %s", tc.method, tc.path, route.Services, route.Match, tc.service)
		}
		if tc.service == "loop-console" && len(middlewareNames(*route)) == 0 {
			t.Errorf("%s %s: the console route has no middlewares; it must carry the same edge middlewares as Hydra's", tc.method, tc.path)
		}
	}
}

// Without the console nothing answers in Hydra's place, so registration stays on Hydra.
func TestClientRegistrationStaysOnHydraWithoutTheConsole(t *testing.T) {
	values := writeValues(t, `
identity:
  enabled: true
  host: auth.example.test
`)
	identity := publicIdentityRoutes(t, renderChart(t, uniqueChart(t, "public-routes"), "public-routes", nil, values))
	for _, path := range []string{"/oauth2/register", "/oauth2/register/c-1"} {
		route := routeFor(t, identity, "auth.example.test", http.MethodPost, path)
		if route == nil || len(route.Services) != 1 || route.Services[0].Name != "ory-hydra-public" {
			t.Errorf("POST %s goes to %+v with console.enabled unset, want ory-hydra-public", path, route)
		}
	}
}

func publicIdentityRoutes(t *testing.T, out string) []renderedRoute {
	t.Helper()
	for _, ir := range ingressRoutesIn(t, out) {
		if ir.Metadata.Name == "public-identity" {
			return ir.Spec.Routes
		}
	}
	t.Fatal("no IngressRoute named public-identity rendered")
	return nil
}

// routeFor picks the route Traefik serves the request with: the matching route of highest
// priority.
func routeFor(t *testing.T, routes []renderedRoute, host, method, path string) *renderedRoute {
	t.Helper()
	var best *renderedRoute
	for i, r := range routes {
		ok, err := traefikRuleMatches(r.Match, host, method, path)
		if err != nil {
			t.Fatalf("rule %q: %v", r.Match, err)
		}
		if ok && (best == nil || r.Priority > best.Priority) {
			best = &routes[i]
		}
	}
	return best
}

// traefikRuleMatches evaluates the subset of Traefik v3 rule syntax the identity routes use:
// Host, Method, Path, PathPrefix and PathRegexp joined by &&, || and !, with parentheses. Any other
// matcher is an error, so a new matcher in the template fails the test instead of being
// read wrong.
func traefikRuleMatches(rule, host, method, path string) (bool, error) {
	p := &ruleParser{src: rule, host: host, method: method, path: path}
	v, err := p.or()
	if err != nil {
		return false, err
	}
	p.space()
	if p.pos != len(p.src) {
		return false, fmt.Errorf("unexpected %q at %d", p.src[p.pos:], p.pos)
	}
	return v, nil
}

type ruleParser struct {
	src, host, method, path string
	pos                     int
}

func (p *ruleParser) space() {
	for p.pos < len(p.src) && p.src[p.pos] == ' ' {
		p.pos++
	}
}

func (p *ruleParser) eat(tok string) bool {
	p.space()
	if strings.HasPrefix(p.src[p.pos:], tok) {
		p.pos += len(tok)
		return true
	}
	return false
}

func (p *ruleParser) or() (bool, error) {
	v, err := p.and()
	for err == nil && p.eat("||") {
		var w bool
		w, err = p.and()
		v = v || w
	}
	return v, err
}

func (p *ruleParser) and() (bool, error) {
	v, err := p.unary()
	for err == nil && p.eat("&&") {
		var w bool
		w, err = p.unary()
		v = v && w
	}
	return v, err
}

func (p *ruleParser) unary() (bool, error) {
	if p.eat("!") {
		v, err := p.unary()
		return !v, err
	}
	if p.eat("(") {
		v, err := p.or()
		if err == nil && !p.eat(")") {
			err = fmt.Errorf("missing ) at %d", p.pos)
		}
		return v, err
	}
	p.space()
	open := strings.Index(p.src[p.pos:], "(`")
	if open < 0 {
		return false, fmt.Errorf("expected a matcher at %d", p.pos)
	}
	name := p.src[p.pos : p.pos+open]
	p.pos += open + 2
	end := strings.Index(p.src[p.pos:], "`)")
	if end < 0 {
		return false, fmt.Errorf("unterminated %s at %d", name, p.pos)
	}
	arg := p.src[p.pos : p.pos+end]
	p.pos += end + 2
	switch name {
	case "Host":
		return strings.EqualFold(arg, p.host), nil
	case "Method":
		return arg == p.method, nil
	case "Path":
		return arg == p.path, nil
	case "PathPrefix":
		return strings.HasPrefix(p.path, arg), nil
	case "PathRegexp":
		re, err := regexp.Compile(arg)
		if err != nil {
			return false, err
		}
		return re.MatchString(p.path), nil
	}
	return false, fmt.Errorf("matcher %s is not evaluated by this test", name)
}
