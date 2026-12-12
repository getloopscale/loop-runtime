// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// install-config-contract Slice 5 — universal schema fail-fast invariant + the
// loop-runtime-build-cwts referenced-secret contract. Closes INCLUIR TUDO 7/7.
// Reuses helpers from the sibling contract tests (same package `charts`):
// operatorChartDir, renderChart, readFile, setEqual, fileExists.
package charts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// chartsRoot resolves the published-charts dir.
func chartsRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "charts")
}

// chartType returns the Chart.yaml `type:` (default "application" when absent).
func chartType(t *testing.T, chartDir string) string {
	t.Helper()
	body := readFile(t, filepath.Join(chartDir, "Chart.yaml"))
	for _, line := range strings.Split(body, "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "type:") {
			return strings.TrimSpace(strings.TrimPrefix(s, "type:"))
		}
	}
	return "application"
}

// TestAllPublishedChartsSchemaFailFast — universal invariant (D1): every non-library
// chart under charts/ MUST ship values.schema.json with root additionalProperties:false,
// so a typo'd top-level Helm value fails `helm install` instead of being silently ignored.
func TestAllPublishedChartsSchemaFailFast(t *testing.T) {
	root := chartsRoot(t)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read charts dir: %v", err)
	}
	checked := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if !fileExists(filepath.Join(dir, "Chart.yaml")) {
			continue
		}
		if chartType(t, dir) == "library" {
			continue // loop-runtime-common — no installable values surface
		}
		schemaPath := filepath.Join(dir, "values.schema.json")
		if !fileExists(schemaPath) {
			t.Errorf("%s: missing values.schema.json (non-library chart must ship a fail-fast schema)", e.Name())
			continue
		}
		var schema map[string]any
		if err := json.Unmarshal([]byte(readFile(t, schemaPath)), &schema); err != nil {
			t.Errorf("%s: values.schema.json parse: %v", e.Name(), err)
			continue
		}
		checked++
		if ap, ok := schema["additionalProperties"]; !ok || ap != false {
			t.Errorf("%s: root values.schema.json must set additionalProperties:false (fail-fast) — got %v", e.Name(), ap)
		}
	}
	if checked == 0 {
		t.Fatal("no non-library charts checked — glob/path error (guard would be vacuous)")
	}
}

var secretRefNameRe = regexp.MustCompile(`(?m)secretRef:\s*\n\s*name:\s*([A-Za-z0-9][A-Za-z0-9._-]*)`)

// renderedSecretRefNames returns the set of secret NAMES referenced by `secretRef:`
// blocks in rendered helm output — ONLY the name immediately under each secretRef
// (EC-4: container/template `name:` fields must NOT be collected).
func renderedSecretRefNames(out string) []string {
	seen := map[string]bool{}
	for _, m := range secretRefNameRe.FindAllStringSubmatch(out, -1) {
		seen[m[1]] = true
	}
	var names []string
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// buildCwtsDefaultSecret is the Secret loop-runtime-build-cwts reads MinIO
// credentials from when minio.existingSecret is not overridden.
const buildCwtsDefaultSecret = "loop-runtime-minio-credentials"

// TestBuildCwtsSecretContract — loop-runtime-build-cwts consumes loop-runtime-minio-credentials by
// reference. Asserts (EC-4): (a) the default render references exactly that Secret by
// name; (b) the minio.existingSecret seam overrides the rendered name.
func TestBuildCwtsSecretContract(t *testing.T) {
	c := operatorChartDir(t, "loop-runtime-build-cwts")

	// (a) NAME — the rendered secretRef name is the default Secret.
	refs := renderedSecretRefNames(renderChart(t, c, defaultRelease, nil))
	if len(refs) == 0 {
		t.Fatalf("loop-runtime-build-cwts: no secretRef name rendered (guard vacuous)")
	}
	setEqual(t, "loop-runtime-build-cwts referenced secret name", []string{buildCwtsDefaultSecret}, refs)

	// (b) SEAM — existingSecret override changes the rendered name to exactly the override.
	custom := renderedSecretRefNames(renderChart(t, c, defaultRelease, map[string]string{"minio.existingSecret": "probe-secret"}))
	setEqual(t, "loop-runtime-build-cwts existingSecret override", []string{"probe-secret"}, custom)
}
