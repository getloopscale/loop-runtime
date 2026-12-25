// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Where the operators find Gitea, read from the render instead of from a patch
// applied to live objects after `helmfile sync` (principle_violations#234).
package charts

import (
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/gitearepo"
	"gopkg.in/yaml.v3"
)

// Gitea is installed by core.helmfile into loop-runtime-system in every environment,
// which is the address gitearepo.DefaultInternalURL names. Asserting the
// helmfile's rendered value against the constant pins the helmfile's
// $giteaNamespace to it as well (issue #354).
const giteaInternalURL = gitearepo.DefaultInternalURL

// Bug #57: GITEA_URL set on the operators. Only the tenant operator reads it.
func TestTenantOperatorIsToldWhereCoreInstallsGitea(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "prod", "loop-runtime-tenant-operator",
		"charts/loop-runtime-tenant-operator", helmfileCoreEnv...)
	if got := configMapData(t, rendered, "loop-runtime-tenant-operator")["GITEA_URL"]; got != giteaInternalURL {
		t.Errorf("tenant operator GITEA_URL = %v, want %q", got, giteaInternalURL)
	}
}

// Bug #59: the operators' Gitea egress patched from namespace `gitea` to
// `loop-runtime-system`. Every environment's Gitea is in loop-runtime-system.
func TestOperatorsReachGiteaInTheNamespaceCoreInstallsItIn(t *testing.T) {
	for _, release := range []string{"loop-runtime-tenant-operator", "loop-runtime-platform-operator"} {
		t.Run(release, func(t *testing.T) {
			rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "prod", release,
				"charts/"+release, helmfileCoreEnv...)
			namespaces := giteaEgressNamespaces(t, rendered, release)
			if strings.Join(namespaces, ",") != "loop-runtime-system" {
				t.Errorf("%s egress on port 3000 reaches namespaces %v, want exactly [loop-runtime-system]", release, namespaces)
			}
		})
	}
}

// giteaEgressNamespaces returns the namespaces the release's NetworkPolicy
// lets it reach on Gitea's port.
func giteaEgressNamespaces(t *testing.T, rendered, name string) []string {
	t.Helper()
	np := renderedObject(t, rendered, "NetworkPolicy", name)
	if np == nil {
		t.Fatalf("no NetworkPolicy %q in the render", name)
	}
	var namespaces []string
	rules, _ := dig(np, "spec", "egress").([]any)
	for _, rule := range rules {
		if !rulePermitsPort(rule, 3000) {
			continue
		}
		peers, _ := dig(rule, "to").([]any)
		for _, peer := range peers {
			if ns, ok := dig(peer, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name").(string); ok {
				namespaces = append(namespaces, ns)
			}
		}
	}
	return namespaces
}

func rulePermitsPort(rule any, port int) bool {
	ports, _ := dig(rule, "ports").([]any)
	for _, p := range ports {
		if dig(p, "port") == port {
			return true
		}
	}
	return false
}

// renderYAML encodes one rendered object back to YAML, for assertions on its text.
func renderYAML(t *testing.T, obj any) string {
	t.Helper()
	b, err := yaml.Marshal(obj)
	if err != nil {
		t.Fatalf("encode the rendered object: %v", err)
	}
	return string(b)
}
