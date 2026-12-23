// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// loop-runtime-api install-config-contract hermetic guards (Slice 3). Homed as Go per
// the un-homed-logic gate (NOT bash). The two-plane invariant is executable: every
// secret value declared in values.yaml renders into the Secret, and the rendered
// ConfigMap and Secret never share a key. Keys come from the RENDERED chart output
// (helm template), not a static template parse (EC-1).
package charts

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// apiChartDir resolves the PUBLISHED loop-runtime-api chart. The name exists in both
// chart trees, so it is reached by tree, never by bare name.
func apiChartDir(t *testing.T) string {
	t.Helper()
	return publishedChart(t, "loop-runtime-api")
}

// chartSecretKeys returns the keys a chart renders into its Secret when every
// string value under `secrets:` in its values.yaml is set. Each rendered key must
// map back to one of those values (camelAPI), and every value must render a key,
// so values.yaml and the secret template cannot drift apart. A chart with no
// secret values returns nil.
func chartSecretKeys(t *testing.T, c string) []string {
	t.Helper()
	var values struct {
		Secrets map[string]any `yaml:"secrets"`
	}
	if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join(c, "values.yaml"))), &values); err != nil {
		t.Fatalf("%s/values.yaml: %v", c, err)
	}
	set := map[string]string{}
	for name, v := range values.Secrets {
		if name == "existingSecret" {
			continue
		}
		if _, ok := v.(string); ok {
			set["secrets."+name] = "x"
		}
	}
	if len(set) == 0 {
		return nil
	}
	withStore := map[string]string{}
	for k, v := range set {
		withStore[k] = v
	}
	// The schema refuses an object store key pair with no endpoint to send it to.
	withStore["config.minioEndpoint"] = "https://objects.example.test"
	keys := renderedKeys(t, renderChart(t, c, defaultRelease, withStore), "Secret")
	for _, k := range keys {
		if _, ok := set["secrets."+camelAPI(k)]; !ok {
			t.Errorf("%s: rendered Secret key %q has no secrets.%s value in values.yaml", c, k, camelAPI(k))
		}
	}
	if len(keys) != len(set) {
		t.Errorf("%s: %d secret values in values.yaml rendered %d Secret keys %v", c, len(set), len(keys), keys)
	}
	return keys
}

// camelAPI mirrors the generator's ENV->camelCase value-name mapping.
func camelAPI(env string) string {
	parts := strings.Split(strings.ToLower(env), "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// renderedKeys decodes helm multi-doc output and returns the data/stringData
// keys of the first document matching kind.
func renderedKeys(t *testing.T, out, kind string) []string {
	t.Helper()
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc == nil || doc["kind"] != kind {
			continue
		}
		var data map[string]any
		if d, ok := doc["stringData"].(map[string]any); ok {
			data = d
		} else if d, ok := doc["data"].(map[string]any); ok {
			data = d
		}
		var keys []string
		for k := range data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys
	}
	return nil
}

func setEqual(t *testing.T, label string, want, got []string) {
	t.Helper()
	wm := map[string]bool{}
	gm := map[string]bool{}
	for _, k := range want {
		wm[k] = true
	}
	for _, k := range got {
		gm[k] = true
	}
	var missing, extra []string
	for k := range wm {
		if !gm[k] {
			missing = append(missing, k)
		}
	}
	for k := range gm {
		if !wm[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("%s NOT set-equal:\n  documented-but-not-rendered: %v\n  rendered-but-not-documented: %v", label, missing, extra)
	}
}

// T3.2 — config/secret separation: rendered ConfigMap keys have EMPTY intersection
// with the SECRET key set (EC-2 set-based, not name-pattern).
func TestLoopRuntimeApiConfigSecretSeparation(t *testing.T) {
	c := apiChartDir(t)
	secretSet := map[string]bool{}
	for _, k := range chartSecretKeys(t, c) {
		secretSet[k] = true
	}
	if len(secretSet) == 0 {
		t.Fatal("rendered Secret has zero keys — separation guard would pass vacuously (review F2)")
	}
	out := renderChart(t, c, defaultRelease, nil)
	for _, k := range renderedKeys(t, out, "ConfigMap") {
		if secretSet[k] {
			t.Errorf("secret key %q rendered into the ConfigMap (two planes crossed)", k)
		}
	}
}

// T3.2 — no committed values*.yaml inlines a secret value (+ scanner self-checks).
func TestLoopRuntimeApiNoInlineSecret(t *testing.T) {
	c := apiChartDir(t)
	files, _ := filepath.Glob(filepath.Join(c, "values*.yaml"))
	if len(files) == 0 {
		t.Fatal("no values*.yaml to scan")
	}
	for _, f := range files {
		if v := scanInlineSecret(readFile(t, f)); len(v) > 0 {
			t.Errorf("inline secret in %s: %v", filepath.Base(f), v)
		}
	}
	if len(scanInlineSecret("config:\n  foo: bar\nSTRIPE_API_KEY: sk_live_planted123\n")) == 0 {
		t.Error("scanner FAILED to flag a planted inline secret")
	}
	if len(scanInlineSecret("existingSecret: \"\"\nimage:\n  tag: \"!!changeme!!\"\n")) != 0 {
		t.Error("scanner false-positive on sentinel/empty")
	}
}

// T2.2 — the 3 ESO examples are valid YAML, cover every secret key, target the chart Secret.
func TestLoopRuntimeApiESOExamples(t *testing.T) {
	c := apiChartDir(t)
	want := chartSecretKeys(t, c)
	if len(want) == 0 {
		t.Fatal("rendered Secret has zero keys — ESO coverage check would pass vacuously")
	}
	for _, fn := range []string{"eso-openbao.yaml", "eso-aws-sm.yaml", "eso-gcp-sm.yaml"} {
		body := readFile(t, filepath.Join(c, "examples", fn))
		dec := yaml.NewDecoder(strings.NewReader(body))
		for {
			var doc any
			if err := dec.Decode(&doc); err != nil {
				if err.Error() == "EOF" {
					break
				}
				t.Errorf("%s invalid YAML: %v", fn, err)
				break
			}
		}
		for _, tok := range []string{"kind: ClusterSecretStore", "kind: ExternalSecret", "name: loop-runtime-api-secrets"} {
			if !strings.Contains(body, tok) {
				t.Errorf("%s missing %q", fn, tok)
			}
		}
		for _, k := range want {
			if !strings.Contains(body, "secretKey: "+k) {
				t.Errorf("%s missing secretKey %s", fn, k)
			}
		}
	}
}

// F3 (review) — fail-closed: secrets.create=false without existingSecret must NOT render
// a dangling secretRef; the template must fail loudly instead of producing an un-startable pod.
func TestLoopRuntimeApiSecretSourceFailClosed(t *testing.T) {
	c := apiChartDir(t)
	// Invalid combo → helm template MUST fail.
	out, err := renderChartE(t, c, defaultRelease, map[string]string{"secrets.create": "false"})
	if err == nil {
		t.Errorf("helm template with secrets.create=false + no existingSecret should FAIL (dangling secretRef), but succeeded:\n%s", out)
	}
	// Valid combo (existingSecret) → must succeed even with create=false.
	if _, err := renderChartE(t, c, defaultRelease, map[string]string{
		"secrets.create": "false", "secrets.existingSecret": "loop-runtime-api-secrets",
	}); err != nil {
		t.Errorf("helm template with create=false + existingSecret should succeed: %v", err)
	}
}

// T3.1 — Reloader annotation present iff enabled (opt-in, back-compat).
func TestLoopRuntimeApiReloaderOptIn(t *testing.T) {
	c := apiChartDir(t)
	if !strings.Contains(renderChart(t, c, defaultRelease, map[string]string{"reloader.enabled": "true"}), "reloader.stakater.com/auto") {
		t.Error("reloader annotation absent when reloader.enabled=true")
	}
	if strings.Contains(renderChart(t, c, defaultRelease, nil), "reloader.stakater.com") {
		t.Error("reloader annotation leaked into default render (must be opt-in)")
	}
}

// T1.2 — values.example.yaml is sentinel-only and renders.
func TestLoopRuntimeApiValuesExample(t *testing.T) {
	c := apiChartDir(t)
	ex := readFile(t, filepath.Join(c, "values.example.yaml"))
	if regexp.MustCompile(`(?i)sk_(live|test)_[a-z0-9]|whsec_[a-z0-9]|\b[a-f0-9]{32,}\b`).MatchString(ex) {
		t.Error("values.example.yaml appears to contain a real secret value")
	}
	if !strings.Contains(ex, "existingSecret") {
		t.Error("values.example.yaml missing existingSecret")
	}
	if renderChart(t, c, defaultRelease, nil, filepath.Join(c, "values.example.yaml")) == "" {
		t.Error("values.example.yaml rendered empty")
	}
}
