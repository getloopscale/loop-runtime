// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// The k6 Job and the k6-operator manifests stopped matching the platform: they called the
// API on 8080 (its Service listens on 3001), read a service-auth Secret that no environment
// creates, wrote metrics to a Prometheus that does not exist, and seeded tenants with SQL, so
// no Tenant CR existed for them (#527). These tests read the manifests the runner applies and
// compare them with the chart and the environment they target.

package unit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const k6Dir = "infra/tests/performance/k6"

// k6Manifests are every manifest that starts k6 in a cluster.
func k6Manifests(t *testing.T) []string {
	t.Helper()
	paths := []string{filepath.Join(k6Dir, "job-template.yaml")}
	more, err := filepath.Glob(filepath.Join(repoRoot(), k6Dir, "manifests", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range more {
		rel, err := filepath.Rel(repoRoot(), p)
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, rel)
	}
	return paths
}

type envVar struct {
	Name      string         `yaml:"name"`
	Value     string         `yaml:"value"`
	ValueFrom map[string]any `yaml:"valueFrom"`
}

// k6Env returns every container env entry in a manifest, whatever the kind.
func k6Env(t *testing.T, rel string) []envVar {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader([]byte(readRepoFile(t, rel))))
	var out []envVar
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		collectEnv(t, doc, &out)
	}
	return out
}

func collectEnv(t *testing.T, node any, out *[]envVar) {
	switch n := node.(type) {
	case map[string]any:
		for key, child := range n {
			if list, ok := child.([]any); ok && key == "env" {
				for _, item := range list {
					raw, err := yaml.Marshal(item)
					if err != nil {
						t.Fatal(err)
					}
					var v envVar
					if err := yaml.Unmarshal(raw, &v); err != nil {
						t.Fatal(err)
					}
					*out = append(*out, v)
				}
				continue
			}
			collectEnv(t, child, out)
		}
	case []any:
		for _, child := range n {
			collectEnv(t, child, out)
		}
	}
}

func apiServicePort(t *testing.T) int {
	t.Helper()
	var values struct {
		Service struct {
			Port int `yaml:"port"`
		} `yaml:"service"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "charts", "loop-runtime-api", "values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	if values.Service.Port == 0 {
		t.Fatal("charts/loop-runtime-api/values.yaml has no service.port")
	}
	return values.Service.Port
}

// metricsStoreWriteURL is where k6 must write: the Service monitoring/metrics-store that
// the core prometheus release renders for an environment with a metrics store.
func metricsStoreWriteURL(t *testing.T) string {
	t.Helper()
	var env struct {
		MetricsStore struct {
			Port int `yaml:"port"`
		} `yaml:"metricsStore"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helmfile", "environments", "staging.yaml")), &env); err != nil {
		t.Fatal(err)
	}
	if env.MetricsStore.Port == 0 {
		t.Fatal("the staging environment has no metricsStore.port")
	}
	return fmt.Sprintf("http://metrics-store.monitoring.svc.cluster.local:%d/api/v1/write", env.MetricsStore.Port)
}

var apiServiceURL = regexp.MustCompile(`loop-runtime-api\.loop-runtime-system\.svc\.cluster\.local:(\d+)`)

func TestK6ReachesTheAPIOnItsServicePort(t *testing.T) {
	want := apiServicePort(t)
	for _, rel := range k6Manifests(t) {
		for _, v := range k6Env(t, rel) {
			for _, m := range apiServiceURL.FindAllStringSubmatch(v.Value, -1) {
				if got, _ := strconv.Atoi(m[1]); got != want {
					t.Errorf("%s: %s calls the API on port %d; its Service listens on %d", rel, v.Name, got, want)
				}
			}
		}
	}
}

// A test tenant is a real signup the script makes, so no k6 run reads a Secret: the one
// the manifests read, loop-runtime-api-secrets, exists in no environment.
func TestK6ReadsNoSecret(t *testing.T) {
	for _, rel := range k6Manifests(t) {
		for _, v := range k6Env(t, rel) {
			if v.ValueFrom != nil {
				t.Errorf("%s: %s is read from %v; a k6 run needs no Secret", rel, v.Name, v.ValueFrom)
			}
		}
	}
}

func TestK6WritesToTheMetricsStore(t *testing.T) {
	want := metricsStoreWriteURL(t)
	for _, rel := range k6Manifests(t) {
		if !strings.Contains(readRepoFile(t, rel), "grafana/k6") {
			continue // RBAC, alert rules: nothing that runs k6
		}
		found := false
		for _, v := range k6Env(t, rel) {
			if v.Name != "K6_PROMETHEUS_RW_SERVER_URL" {
				continue
			}
			found = true
			if v.Value != want && v.Value != "${K6_PROMETHEUS_RW_SERVER_URL}" {
				t.Errorf("%s writes to %q, want %q", rel, v.Value, want)
			}
		}
		if !found {
			t.Errorf("%s sets no K6_PROMETHEUS_RW_SERVER_URL", rel)
		}
	}

	runner := readRepoFile(t, "infra", "tests", "runner", "run-k6.sh")
	def := regexp.MustCompile(`K6_PROMETHEUS_RW_SERVER_URL="\$\{K6_PROMETHEUS_RW_SERVER_URL:-([^}]+)\}"`).FindStringSubmatch(runner)
	if def == nil {
		t.Fatal("run-k6.sh sets no default for K6_PROMETHEUS_RW_SERVER_URL")
	}
	if def[1] != want {
		t.Errorf("run-k6.sh writes to %q by default, want %q", def[1], want)
	}
}

// Seeding by SQL left tenants without a Tenant CR; the scripts sign up through the API.
func TestK6SeedsNoTenantBySQL(t *testing.T) {
	for _, rel := range k6Manifests(t) {
		body := readRepoFile(t, rel)
		for _, marker := range []string{"psql", "INSERT INTO", "DATABASE_URL"} {
			if strings.Contains(body, marker) {
				t.Errorf("%s still seeds the database (%q)", rel, marker)
			}
		}
	}
	scripts, err := filepath.Glob(filepath.Join(repoRoot(), k6Dir, "scripts", "*.js"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range scripts {
		body, err := os.ReadFile(p) // #nosec G304
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "seedTenants(") {
			t.Errorf("%s does not sign up its tenants with seedTenants", filepath.Base(p))
		}
	}
}

// loop-console is dropping the HS256 token it exchanges a session for, and keeps the
// session cookie. A script on the exchange would lose its login with it.
func TestK6SignsInWithTheSessionCookie(t *testing.T) {
	var scripts []string
	for _, pattern := range []string{"*.js", "lib/*.js"} {
		found, err := filepath.Glob(filepath.Join(repoRoot(), k6Dir, "scripts", pattern))
		if err != nil {
			t.Fatal(err)
		}
		scripts = append(scripts, found...)
	}
	if len(scripts) == 0 {
		t.Fatal("found no k6 script")
	}
	for _, p := range scripts {
		body, err := os.ReadFile(p) // #nosec G304
		if err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{"/v1/auth/session/token", "tenant.token"} {
			if strings.Contains(string(body), marker) {
				t.Errorf("%s still signs in with the exchanged token (%q)", filepath.Base(p), marker)
			}
		}
	}
}

// A rate or a percentile with no sample passes its threshold, so a run in which every
// upload was refused passed all the build and deploy targets. A counter with no sample
// is 0, and fails.
func TestK6RunWithoutALiveDeployFails(t *testing.T) {
	for level, thresholds := range k6ThresholdsByLevel(t) {
		exprs := thresholds["loop_runtime_app_live_total"]
		if len(exprs) != 1 || exprs[0] != "count>=1" {
			t.Errorf("level %s passes with no live deploy: loop_runtime_app_live_total = %v, want [count>=1]", level, exprs)
		}
	}
}

// k6 evaluates a script's options when it builds the archive, so a setting that only
// reaches the Job changes the number of tenants and not the number of VUs.
func TestK6ArchiveIsBuiltWithTheRunSettings(t *testing.T) {
	bin := t.TempDir()
	argsFile := filepath.Join(bin, "k6-args")
	stubs := map[string]string{
		"k6":      "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$K6_STUB_ARGS\"\nwhile [ $# -gt 0 ]; do [ \"$1\" = -O ] && : > \"$2\"; shift; done\n",
		"kubectl": "#!/bin/sh\n[ \"$1 $2\" = 'config current-context' ] && echo staging-test\n[ -t 0 ] || cat > /dev/null\nexit 0\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil { // #nosec G306
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tests", "runner", "run-k6.sh"), "scripts/sandbox-churn.js", "2")
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"K6_STUB_ARGS="+argsFile, "K6_BIN=k6", "K6_ARCHIVE_ONLY=1", "K6_KUBE_CONTEXT=", "K6_SANDBOX_RATE=3")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run-k6.sh: %v\n%s", err, out)
	}
	args, err := os.ReadFile(argsFile) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"K6_TENANTS=2", "K6_SANDBOX_RATE=3"} {
		if !strings.Contains(string(args), "-e\n"+want+"\n") {
			t.Errorf("k6 archive was not given -e %s; got %q", want, args)
		}
	}
}
