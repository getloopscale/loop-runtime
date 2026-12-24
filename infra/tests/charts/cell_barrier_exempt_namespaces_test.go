// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
	"github.com/getloopscale/loop-runtime/pkg/naming"
	"gopkg.in/yaml.v3"
)

// The namespaces of the cluster itself, which the barrier server always exempts
// (barrier.ClusterNamespaces): kube-public and kube-node-lease hold no release.
var clusterNamespaces = []string{"default", "kube-system", "kube-public", "kube-node-lease"}

// cellPlatformNamespaces are the namespaces the releases of a cell render into, in every
// environment and cell: each release's namespace, every namespaced object's and every
// Namespace a release creates.
func cellPlatformNamespaces(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{} // namespace to where it was first seen
	add := func(ns, where string) {
		if _, seen := found[ns]; ns != "" && !seen {
			found[ns] = where
		}
	}
	for _, c := range cellRenders(t) {
		for _, r := range c.releases {
			add(r.Namespace, fmt.Sprintf("release %s in %s %s", r.Name, c.env, c.cell))
		}
		for release, out := range c.rendered {
			where := fmt.Sprintf("a render of %s in %s %s", release, c.env, c.cell)
			for _, doc := range renderedObjects(t, out) {
				if doc["kind"] == "Namespace" {
					add(fmt.Sprint(dig(doc, "metadata", "name")), where)
				}
				if ns, ok := dig(doc, "metadata", "namespace").(string); ok {
					add(ns, where)
				}
			}
		}
	}
	return found
}

// barrierExemptNamespaces are the namespaces the cell's barrier server exempts, as the
// admission policies chart starts it: --exempt-namespaces, its own namespace and the cluster's.
func barrierExemptNamespaces(t *testing.T) []string {
	t.Helper()
	chart := publishedChart(t, "loop-runtime-admission-policies")
	if _, err := chartrender.NewOptions(chart, ""); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("helm", "template", "admission-policies", chart, "--namespace", "cosign-system", //nolint:gosec // G204: helm on PATH, on a chart of this repository
		"--set", "cellBarrier.enabled=true", "--set", "cellBarrier.image.tag=test", "--show-only", "templates/cell-barrier.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	deploy := renderedObject(t, string(out), "Deployment", "loop-runtime-barrier")
	if deploy == nil {
		t.Fatal("the chart renders no loop-runtime-barrier Deployment")
	}
	exempt := slices.Clone(clusterNamespaces)
	var told bool
	for _, a := range asSlice(dig(deploy, "spec", "template", "spec", "containers", 0, "args")) {
		arg := fmt.Sprint(a)
		if list, ok := strings.CutPrefix(arg, "--exempt-namespaces="); ok {
			told = true
			exempt = append(exempt, strings.Split(list, ",")...)
		}
		if ns, ok := strings.CutPrefix(arg, "--platform-namespace="); ok {
			exempt = append(exempt, ns)
		}
	}
	if !told {
		t.Fatal("the chart starts the barrier server without --exempt-namespaces")
	}
	slices.Sort(exempt)
	return slices.Compact(exempt)
}

// The barrier's registrations that read no label fail closed in every namespace but the
// exempt ones, which they tell by request.namespace (#1407). So the exempt list is the cell's
// platform namespaces, exactly: one left out loses its CREATEs while the barrier is down, and
// one too many is a name the barrier would not guard if an environment ever took it.
func TestTheBarrierExemptsExactlyTheCellsPlatformNamespaces(t *testing.T) {
	platform := cellPlatformNamespaces(t)
	exempt := barrierExemptNamespaces(t)
	for ns, where := range platform {
		if !slices.Contains(exempt, ns) {
			t.Errorf("namespace %s (%s) is not exempt: a barrier down refuses every CREATE there; add it to --exempt-namespaces in templates/cell-barrier.yaml", ns, where)
		}
	}
	for _, ns := range exempt {
		if _, rendered := platform[ns]; !rendered && !slices.Contains(clusterNamespaces, ns) {
			t.Errorf("namespace %s is exempt and no release of the cell renders into it: remove it from --exempt-namespaces", ns)
		}
	}
}

// An environment's namespace is loop-runtime-<tenant>-<project>-<env> (naming.Namespace), and
// no choice of the three names gives an exempt namespace: the barrier guards every
// environment. A tenant that names an environment after a platform namespace gets a namespace
// of its own.
func TestNoEnvironmentNamespaceIsExemptFromTheBarrier(t *testing.T) {
	exempt := barrierExemptNamespaces(t)
	for _, ns := range exempt {
		// Each part may hold hyphens, so every pair of hyphens after the prefix is a
		// candidate split.
		if rest, ok := strings.CutPrefix(ns, "loop-runtime-"); ok {
			for i := range len(rest) {
				for j := i + 1; j < len(rest); j++ {
					if rest[i] != '-' || rest[j] != '-' {
						continue
					}
					tenant, project, env := rest[:i], rest[i+1:j], rest[j+1:]
					if got, err := naming.Namespace(tenant, project, env); err == nil && got == ns {
						t.Errorf("tenant %q, project %q and environment %q make namespace %s, which the barrier exempts", tenant, project, env, ns)
					}
				}
			}
		}
		// The environment named after the namespace lives elsewhere.
		got, err := naming.Namespace("acme", "shop", ns)
		if err != nil {
			continue // a name the namespace formula refuses is no environment either
		}
		if slices.Contains(exempt, got) {
			t.Errorf("an environment named %s lives in %s, which the barrier exempts", ns, got)
		}
	}
	// The formula refuses an environment with no project or no name, so no shorter name
	// reaches an exempt one such as loop-runtime-system.
	for _, parts := range [][3]string{{"system", "", ""}, {"edge", "canary", ""}, {"", "sandbox", "x"}} {
		if got, err := naming.Namespace(parts[0], parts[1], parts[2]); err == nil {
			t.Errorf("naming.Namespace%q = %s, want a refusal", parts, got)
		}
	}
}

// renderedObjects returns every rendered document that is an object.
func renderedObjects(t *testing.T, rendered string) []map[string]any {
	t.Helper()
	var found []map[string]any
	dec := yaml.NewDecoder(strings.NewReader(rendered))
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return found
		}
		if err != nil {
			t.Fatalf("decode rendered manifests: %v", err)
		}
		if m, ok := doc.(map[string]any); ok {
			found = append(found, m)
		}
	}
}
