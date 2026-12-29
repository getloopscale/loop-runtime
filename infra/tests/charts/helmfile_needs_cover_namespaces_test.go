// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// A release that writes an object into a namespace another release installs into must list
// that release in its needs. Helm creates a release's namespace when it installs the release
// (--create-namespace), and helmfile installs releases with no path between them at the same
// time, so the object can arrive before its namespace exists. On a fresh cluster the install
// then fails with `namespaces "..." not found`. public-routes wrote its MCP route into
// loop-runtime-mcp, which mcp-gateway creates, and every nightly staging rebuild from
// 2026-12-20 failed its first core sync on it; only a second sync, run because retry.sh took
// helmfile's own --timeout argument for a transient error, got past it.
//
// The objects are read from the manifests of the releases that install a chart of this
// repository (localReleases); a third-party chart's are not rendered here.
//
// checkedNamespaces are the namespaces the rule holds for today. The same check finds other
// writes without a need, most into namespaces a script creates before the sync on some
// environments and not others; they are being sorted out in #1849, and each joins
// this list once its order is proved.
var checkedNamespaces = map[string]bool{
	"loop-runtime-mcp": true,
}

func TestEveryReleaseNeedsTheReleaseThatCreatesTheNamespaceItWritesTo(t *testing.T) {
	environments := map[string][]string{
		"core.helmfile.yaml.gotmpl":    helmfileEnvironments(t),
		"build.helmfile.yaml.gotmpl":   deliveryEnvironments(t),
		"cell.helmfile.yaml.gotmpl":    deliveryEnvironments(t),
		"secrets.helmfile.yaml.gotmpl": {"preprod", "prod", "staging", "vault-local"},
	}
	for helmfile, envs := range environments {
		for _, env := range envs {
			t.Run(strings.TrimSuffix(helmfile, ".helmfile.yaml.gotmpl")+"/"+env, func(t *testing.T) {
				t.Parallel()
				checkNeedsCoverNamespaces(t, helmfile, env)
			})
		}
	}
}

func checkNeedsCoverNamespaces(t *testing.T, helmfile, env string) {
	outputs := append(append(append([]string{}, helmfileBuildEnv...), uniqueEnvOutputs(env)...), managedDatabaseEnv...)
	installed := map[string]builtRelease{}
	creators := map[string][]string{} // namespace -> the releases installed into it
	for _, r := range builtReleases(t, outputs, helmfile, env) {
		if r.Installed != nil && !*r.Installed {
			continue
		}
		key := r.Namespace + "/" + r.Name
		installed[key] = r
		creators[r.Namespace] = append(creators[r.Namespace], key)
	}
	var rendered []string
	for _, name := range localReleases(t, helmfile, env) {
		if !slices.Contains(notRendered[env], name) {
			rendered = append(rendered, name)
		}
	}
	if len(rendered) == 0 {
		t.Skipf("%s installs no chart of this repository in %s", helmfile, env)
	}
	renderDir := t.TempDir()
	args := []string{"-f", "infra/helmfile/" + helmfile, "-e", env}
	for _, name := range rendered {
		args = append(args, "--selector", "name="+name)
	}
	args = append(args, "--output-dir", renderDir, "--output-dir-template", "{{ .OutputDir }}/{{ .Release.Namespace }}.{{ .Release.Name }}")
	helmfileRun(t, outputs, append(args, "template")...)

	var reach func(key string, seen map[string]bool)
	reach = func(key string, seen map[string]bool) {
		for _, entry := range installed[key].Needs {
			parts := strings.Split(entry, "/")
			namespace := installed[key].Namespace
			if len(parts) >= 2 {
				namespace = parts[len(parts)-2]
			}
			next := namespace + "/" + parts[len(parts)-1]
			if !seen[next] {
				seen[next] = true
				reach(next, seen)
			}
		}
	}

	keys := make([]string, 0, len(installed))
	for key := range installed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	checked := 0
	for _, key := range keys {
		r := installed[key]
		dir := filepath.Join(renderDir, r.Namespace+"."+r.Name)
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}
		checked++
		writes, own := namespacesWritten(t, dir)
		reachable := map[string]bool{}
		reach(key, reachable)
		for _, namespace := range writes {
			if !checkedNamespaces[namespace] || namespace == r.Namespace || own[namespace] || len(creators[namespace]) == 0 {
				continue
			}
			if !slices.ContainsFunc(creators[namespace], func(c string) bool { return reachable[c] }) {
				t.Errorf("%s writes into namespace %s, which %s creates, and needs none of them",
					key, namespace, strings.Join(creators[namespace], ", "))
			}
		}
	}
	if checked == 0 {
		t.Fatalf("no release of %s rendered in %s: this test checked nothing", helmfile, env)
	}
}

// namespacesWritten returns the namespaces the objects under dir name, sorted, and the
// namespaces dir creates as Namespace objects of its own.
func namespacesWritten(t *testing.T, dir string) ([]string, map[string]bool) {
	t.Helper()
	seen := map[string]bool{}
	own := map[string]bool{}
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		docs, err := decodeDocuments(string(raw))
		if err != nil {
			return err
		}
		for _, doc := range docs {
			object, _ := doc.(map[string]any)
			metadata, _ := object["metadata"].(map[string]any)
			if object["kind"] == "Namespace" {
				if name, ok := metadata["name"].(string); ok {
					own[name] = true
				}
				continue
			}
			if namespace, ok := metadata["namespace"].(string); ok && namespace != "" {
				seen[namespace] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	namespaces := make([]string, 0, len(seen))
	for namespace := range seen {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)
	return namespaces, own
}
