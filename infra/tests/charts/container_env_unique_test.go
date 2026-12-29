// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// A container that declares a variable twice installs with only a warning, but Kubernetes
// cannot compute a patch for it, so the next upgrade of its release fails. That stopped a
// staging deploy of loop-runtime-api (#579).

// uniqueEnvOutputs holds what each environment's render reads from outside the repository.
func uniqueEnvOutputs(env string) []string {
	outputs := append([]string{}, helmfileCoreEnv...)
	switch env {
	case "staging":
		outputs = append(outputs, stagingWithCellOrigins...)
		outputs = append(outputs, "OPENBAO_AWS_KMS_KEY_ID=arn:aws:kms:us-east-1:000000000000:key/test")
	case "preprod", "prod":
		outputs = append(outputs, preprodOutputs...)
	}
	return append(outputs, "LOOP_RUNTIME_CELL_CONTEXT=cell-0")
}

// notRendered names the releases that refuse to render today, by environment (#605). Any
// other refusal fails the test.
var notRendered = map[string][]string{
	"standalone-public": {"loop-console"},
}

// localReleases names the releases of a helmfile that install a chart of this repository.
// The charts that wrap a third party's chart from a registry are left out: rendering one
// downloads it.
func localReleases(t *testing.T, helmfile, env string) []string {
	t.Helper()
	out := helmfileRun(t, uniqueEnvOutputs(env), "-f", "infra/helmfile/"+helmfile, "-e", env, "--output", "json", "list")
	var releases []struct {
		Name      string `json:"name"`
		Chart     string `json:"chart"`
		Enabled   bool   `json:"enabled"`
		Installed bool   `json:"installed"`
	}
	if err := json.Unmarshal([]byte(out), &releases); err != nil {
		t.Fatalf("decode the releases of %s in %s: %v", helmfile, env, err)
	}
	var names []string
	for _, release := range releases {
		if !release.Enabled || !release.Installed || !strings.HasPrefix(release.Chart, "../") ||
			slices.Contains(notRendered[env], release.Name) {
			continue
		}
		dir := filepath.Join(repoRoot(t), "infra", "helmfile", release.Chart)
		raw, err := os.ReadFile(filepath.Join(dir, "Chart.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		var chart struct {
			Dependencies []struct {
				Repository string `yaml:"repository"`
			} `yaml:"dependencies"`
		}
		if err := yaml.Unmarshal(raw, &chart); err != nil {
			t.Fatal(err)
		}
		remote := false
		for _, dependency := range chart.Dependencies {
			remote = remote || !strings.HasPrefix(dependency.Repository, "file://")
		}
		if remote {
			t.Logf("%s: %s wraps a third party's chart, not rendered", env, release.Name)
			continue
		}
		if _, err := chartrender.NewOptions(dir, ""); err != nil {
			t.Fatalf("resolve the dependencies of %s: %v", release.Chart, err)
		}
		names = append(names, release.Name)
	}
	sort.Strings(names)
	return names
}

// repeatedVariables walks a decoded manifest and reports every env list, in a container of
// any kind (init, sidecar, Job, Argo template), that holds a name twice. It also counts the
// env lists it read.
func repeatedVariables(node any, path string) (repeated []string, lists int) {
	switch v := node.(type) {
	case map[string]any:
		if env, ok := v["env"].([]any); ok {
			lists++
			seen := map[string]bool{}
			for _, item := range env {
				variable, ok := item.(map[string]any)
				if !ok {
					continue
				}
				name := fmt.Sprint(variable["name"])
				if seen[name] {
					repeated = append(repeated, fmt.Sprintf("%s (container %v) declares %s more than once", path, v["name"], name))
				}
				seen[name] = true
			}
		}
		for key, child := range v {
			found, n := repeatedVariables(child, path+"."+key)
			repeated, lists = append(repeated, found...), lists+n
		}
	case []any:
		for i, child := range v {
			found, n := repeatedVariables(child, fmt.Sprintf("%s[%d]", path, i))
			repeated, lists = append(repeated, found...), lists+n
		}
	}
	return repeated, lists
}

func repeatedVariablesInRender(t *testing.T, rendered string) (repeated []string, lists int) {
	t.Helper()
	decoder := yaml.NewDecoder(strings.NewReader(rendered))
	for {
		var manifest map[string]any
		err := decoder.Decode(&manifest)
		if errors.Is(err, io.EOF) {
			return repeated, lists
		}
		if err != nil {
			t.Fatalf("decode the render: %v", err)
		}
		name := ""
		if metadata, ok := manifest["metadata"].(map[string]any); ok {
			name = fmt.Sprint(metadata["name"])
		}
		found, n := repeatedVariables(manifest, fmt.Sprintf("%v/%s", manifest["kind"], name))
		repeated, lists = append(repeated, found...), lists+n
	}
}

// localReleaseEnvironments maps each helmfile to the environments its releases are rendered in.
func localReleaseEnvironments(t *testing.T) map[string][]string {
	t.Helper()
	return map[string][]string{
		"core.helmfile.yaml.gotmpl":    helmfileEnvironments(t),
		"build.helmfile.yaml.gotmpl":   deliveryEnvironments(t),
		"cell.helmfile.yaml.gotmpl":    deliveryEnvironments(t),
		"secrets.helmfile.yaml.gotmpl": {"preprod", "prod", "staging", "vault-local"},
	}
}

type localReleaseRender struct {
	names    []string
	rendered string
}

var (
	localReleaseRendersMu sync.Mutex
	localReleaseRenders   = map[string]localReleaseRender{}
)

// renderLocalReleases renders, once per test process, every release of helmfile in env that
// installs a chart of this repository (localReleases), with the environment's own values.
// Every check that reads those renders shares the one render.
func renderLocalReleases(t *testing.T, helmfile, env string) (names []string, rendered string) {
	t.Helper()
	localReleaseRendersMu.Lock()
	defer localReleaseRendersMu.Unlock()
	key := helmfile + "/" + env
	if cached, ok := localReleaseRenders[key]; ok {
		return cached.names, cached.rendered
	}
	names = localReleases(t, helmfile, env)
	if len(names) == 0 {
		t.Fatal("no release of this repository's charts: this test checked nothing")
	}
	args := []string{"-f", "infra/helmfile/" + helmfile, "-e", env}
	for _, name := range names {
		args = append(args, "--selector", "name="+name)
	}
	rendered = helmfileRun(t, uniqueEnvOutputs(env), append(args, "template")...)
	localReleaseRenders[key] = localReleaseRender{names: names, rendered: rendered}
	return names, rendered
}

// forEachLocalReleaseRender runs check, as a subtest per helmfile and environment, on the
// render of that environment's local releases.
func forEachLocalReleaseRender(t *testing.T, check func(t *testing.T, names []string, rendered string)) {
	t.Helper()
	for helmfile, envs := range localReleaseEnvironments(t) {
		for _, env := range envs {
			t.Run(strings.TrimSuffix(helmfile, ".helmfile.yaml.gotmpl")+"/"+env, func(t *testing.T) {
				names, rendered := renderLocalReleases(t, helmfile, env)
				check(t, names, rendered)
			})
		}
	}
}

func TestNoContainerDeclaresAVariableTwice(t *testing.T) {
	forEachLocalReleaseRender(t, func(t *testing.T, names []string, rendered string) {
		repeated, lists := repeatedVariablesInRender(t, rendered)
		for _, violation := range repeated {
			t.Error(violation)
		}
		t.Logf("%d releases, %d env lists: %s", len(names), lists, strings.Join(names, " "))
	})
}

func TestRepeatedVariableIsFoundInInitContainers(t *testing.T) {
	repeated, lists := repeatedVariablesInRender(t, `
kind: Deployment
metadata: {name: api}
spec:
  template:
    spec:
      initContainers:
        - name: migrate
          env: [{name: A, value: "1"}, {name: B}, {name: A}]
      containers:
        - name: api
          env: [{name: A}, {name: B}]
`)
	if lists != 2 || len(repeated) != 1 || !strings.Contains(repeated[0], "container migrate) declares A") {
		t.Fatalf("read %d env lists and found %q, want 2 lists and the repeated A of migrate", lists, repeated)
	}
}
