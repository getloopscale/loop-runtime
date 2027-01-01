// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environments

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// releaseSnapshot is what this test reads of a revision's snapshot: its roots and the hosts
// its IngressRoutes match.
type releaseSnapshot struct {
	Roots []struct {
		Name string `json:"name"`
		Unit string `json:"unit"`
	} `json:"roots"`
	Objects []struct {
		Root     string         `json:"root"`
		Manifest map[string]any `json:"manifest"`
	} `json:"objects"`
}

var matchedHost = regexp.MustCompile("Host\\(`([^`]+)`\\)")

func routeHostsOf(t *testing.T, s releaseSnapshot) []string {
	t.Helper()
	var hosts []string
	for _, o := range s.Objects {
		if o.Manifest["kind"] != "IngressRoute" {
			continue
		}
		spec, _ := o.Manifest["spec"].(map[string]any)
		routes, _ := spec["routes"].([]any)
		for _, r := range routes {
			route, _ := r.(map[string]any)
			match, _ := route["match"].(string)
			for _, m := range matchedHost.FindAllStringSubmatch(match, -1) {
				if !slices.Contains(hosts, m[1]) {
					hosts = append(hosts, m[1])
				}
			}
		}
	}
	return hosts
}

// secretsOf are the Secrets the release's certificates and routes name.
func secretsOf(s releaseSnapshot) []string {
	var secrets []string
	for _, o := range s.Objects {
		spec, _ := o.Manifest["spec"].(map[string]any)
		var name string
		switch o.Manifest["kind"] {
		case "Certificate":
			name, _ = spec["secretName"].(string)
		case "IngressRoute":
			tls, _ := spec["tls"].(map[string]any)
			name, _ = tls["secretName"].(string)
		}
		if name != "" && !slices.Contains(secrets, name) {
			secrets = append(secrets, name)
		}
	}
	return secrets
}

// The revision a deploy records and the registration its hosts go into are read from the same
// custom domains: the release carries one domain root per domain, with the domain's route under
// it and the domain's certificate under the app's component root, which every revision of the
// app shares (#2055), and the registration lists every host a route of the release
// matches and every Secret its certificates and routes name, so the cell admits them all. An app without a domain has no domain root.
func TestTheRegistrationAdmitsEveryRouteOfTheRelease(t *testing.T) {
	const tenant, project, env, base = "tn-a", "shop", "production", "apps.example"
	domains := &fakeDomains{byApp: map[string][]string{"web": {"shop.example.com"}}}
	entries := &fakeEntries{}
	d := &DeliveryRegistration{Entries: entries, Domains: domains, BaseDomain: base}
	deployed := []ports.DeployedApp{{Name: "web", Type: manifests.ServiceTypeServer}, {Name: "api", Type: manifests.ServiceTypeServer}}
	if err := d.AuthorizeAppRoutes(context.Background(), tenant, project, env, deployed); err != nil {
		t.Fatal(err)
	}

	digest := "@sha256:" + "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	render := manifests.RenderInput{
		TenantID: tenant, ProjectID: project, Environment: env, BuildID: "build-1", ReleaseID: "release-1",
		BaseDomain: base, ClusterIssuerName: "letsencrypt", Plan: "pro", AppRequestBodyLimit: 32 << 20,
		Apps: []manifests.AppManifestInput{
			{
				Name: "web", Type: manifests.ServiceTypeServer, Port: 3000, ImageRef: "registry.example/web" + digest,
				CustomDomains: []manifests.CustomDomainInput{{Domain: "shop.example.com", ID: "d1"}},
			},
			{Name: "api", Type: manifests.ServiceTypeServer, Port: 8080, ImageRef: "registry.example/api" + digest},
		},
	}
	raw, err := manifests.RenderSnapshot(render)
	if err != nil {
		t.Fatal(err)
	}
	var s releaseSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}

	var domainRoots []string
	for _, r := range s.Roots {
		if r.Unit == "domain" {
			domainRoots = append(domainRoots, r.Name)
		}
	}
	if len(domainRoots) != 1 {
		t.Fatalf("the release has domain roots %v, want one for shop.example.com", domainRoots)
	}
	var kinds []string
	certificateRoot := ""
	for _, o := range s.Objects {
		if o.Root == domainRoots[0] {
			kinds = append(kinds, o.Manifest["kind"].(string))
		}
		if meta, _ := o.Manifest["metadata"].(map[string]any); o.Manifest["kind"] == "Certificate" && meta["name"] == "tls-cd-shop-example-com" {
			certificateRoot = o.Root
		}
	}
	if !slices.Equal(kinds, []string{"IngressRoute"}) {
		t.Errorf("the domain root %s holds %v, want the domain's IngressRoute", domainRoots[0], kinds)
	}
	webComponent := ""
	for _, r := range s.Roots {
		if r.Unit == "component" && strings.HasSuffix(r.Name, "-web") {
			webComponent = r.Name
		}
	}
	if certificateRoot == "" || certificateRoot != webComponent {
		t.Errorf("the domain's Certificate hangs from %q, want the component root of web %q", certificateRoot, webComponent)
	}

	if !slices.Contains(secretsOf(s), "tls-cd-shop-example-com") {
		t.Fatalf("the release names the Secrets %v, without the custom domain's certificate", secretsOf(s))
	}
	for _, secret := range secretsOf(s) {
		if !slices.Contains(entries.secrets, secret) {
			t.Errorf("the release names the Secret %s, which the registration %v does not admit", secret, entries.secrets)
		}
	}
	hosts := routeHostsOf(t, s)
	if !slices.Contains(hosts, "shop.example.com") {
		t.Fatalf("the release routes %v, without the custom domain", hosts)
	}
	for _, h := range hosts {
		if !slices.Contains(entries.hosts, h) {
			t.Errorf("the release routes %s, which the registration %v does not admit", h, entries.hosts)
		}
	}
}
