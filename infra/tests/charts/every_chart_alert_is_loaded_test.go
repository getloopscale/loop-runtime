// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var alertDeclaration = regexp.MustCompile(`(?m)^\s*- alert:\s*["']?([A-Za-z0-9_]+)`)

var scrapeJobName = regexp.MustCompile(`(?m)^\s*- job_name:\s*["']?([^\s"']+)`)

// alertsDeclaredInSource returns every alert written in a chart template or in a
// PrometheusRule manifest, with the file that declares it. It reads the sources instead of
// rendering them, so an alert behind a value that is off by default counts too.
func alertsDeclaredInSource(t *testing.T) map[string]string {
	t.Helper()
	root := repoRoot(t)
	declared := map[string]string{}
	collect := func(path string) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range alertDeclaration.FindAllStringSubmatch(string(raw), -1) {
			declared[m[1]] = rel
		}
	}
	charts := 0
	err := filepath.WalkDir(filepath.Join(root, "charts"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.Contains(path, string(filepath.Separator)+"templates"+string(filepath.Separator)) {
			before := len(declared)
			collect(path)
			charts += len(declared) - before
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	manifests, err := filepath.Glob(filepath.Join(root, "infra", "helm", "monitoring", "manifests", "prometheusrule-*.yaml"))
	if err != nil || len(manifests) == 0 {
		t.Fatalf("no PrometheusRule manifests (%v)", err)
	}
	for _, m := range manifests {
		collect(m)
	}
	if charts == 0 {
		t.Fatal("no chart template declares an alert, so this would not notice one left out")
	}
	return declared
}

// The self-hosted Sigstore stack runs in no environment, so nothing exports what its alerts
// read and one of them, on an absent series, would page for ever. The test below fails if an
// environment turns the stack's alerts on while the stores still leave them out.
var selfHostedSigstoreAlerts = map[string]bool{
	"charts/loop-runtime-admission-policies/templates/sigstore-alerts.yaml":         true,
	"charts/loop-runtime-admission-policies/templates/sigstore-storage-alerts.yaml": true,
}

// storeReleaseAlerts returns the alerts of the metrics-store release of an environment.
func storeReleaseAlerts(t *testing.T, env string) map[string]bool {
	t.Helper()
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "metrics-store", environmentOutputs(env)...)
	loaded := map[string]bool{}
	groups, _ := dig(values, "serverFiles", "alerting_rules.yml", "groups").([]any)
	for _, g := range groups {
		rules, _ := dig(g, "rules").([]any)
		for _, r := range rules {
			if name, ok := dig(r, "alert").(string); ok {
				loaded[name] = true
			}
		}
	}
	return loaded
}

// Every store evaluates every alert the repository declares: the release on core of each
// environment, production and preprod included, and staging's host. The release read only
// infra/helm/monitoring/manifests, so the alerts of a chart never reached it (#600).
func TestEveryEnvironmentEvaluatesEveryDeclaredAlert(t *testing.T) {
	declared := alertsDeclaredInSource(t)
	covered := 0
	for _, env := range helmfileEnvironments(t) {
		t.Run(env, func(t *testing.T) {
			var loaded map[string]bool
			if environmentFile(t, env)["metricsStore"] != nil {
				loaded = metricsStoreAlerts(t)
			} else {
				loaded = storeReleaseAlerts(t, env)
			}
			covered++
			for name, source := range declared {
				if !loaded[name] && !selfHostedSigstoreAlerts[source] {
					t.Errorf("%s (%s) is declared and the store does not load it", name, source)
				}
			}
			if !hasDeliveryPlane(t, env) {
				return
			}
			policies := helmfileValues(t, "cell.helmfile.yaml.gotmpl", env, "admission-policies", environmentOutputs(env)...)
			if dig(policies, "alerts", "sigstoreEnabled") == true {
				t.Error("the environment turns the self-hosted Sigstore alerts on and its store does not load them")
			}
		})
	}
	if covered < 2 {
		t.Errorf("%d environments checked, want production and preprod at least", covered)
	}
}

// collection is what a cluster's Prometheus release collects: its scrape jobs, without the
// addresses that differ per environment, and whether kube-state-metrics runs.
func collection(t *testing.T, values map[string]any) map[string]bool {
	t.Helper()
	found := map[string]bool{}
	jobs, _ := dig(values, "serverFiles", "prometheus.yml", "scrape_configs").([]any)
	for _, j := range jobs {
		if name, ok := dig(j, "job_name").(string); ok {
			found["job "+name] = true
		}
	}
	// A helm template, so not YAML until the chart renders it.
	extra, _ := values["extraScrapeConfigs"].(string)
	for _, m := range scrapeJobName.FindAllStringSubmatch(extra, -1) {
		found["job "+m[1]] = true
	}
	if dig(values, "kube-state-metrics", "enabled") != false {
		found["kube-state-metrics"] = true
	}
	if len(jobs) == 0 {
		t.Fatal("the release scrapes nothing")
	}
	return found
}

// Staging's validation proves on a running cluster that something exports what each
// delivered alert reads (alert-signals). Preprod and production collect the same, so an
// alert that has a series on staging has one there too.
func TestPreprodAndProductionCollectWhatStagingCollects(t *testing.T) {
	for _, c := range []struct{ helmfile, release string }{
		{"core.helmfile.yaml.gotmpl", "prometheus"},
		{"build.helmfile.yaml.gotmpl", "prometheus-agent"},
		{"cell.helmfile.yaml.gotmpl", "prometheus-agent"},
		{"secrets.helmfile.yaml.gotmpl", "prometheus-agent"},
	} {
		outputs := func(env string) []string {
			return append([]string{"OPENBAO_AWS_KMS_KEY_ID=key"}, environmentOutputs(env)...)
		}
		staging := collection(t, helmfileValues(t, c.helmfile, "staging", c.release, outputs("staging")...))
		for _, env := range []string{"preprod", "prod"} {
			// Production declares no OpenBao yet, so its secrets cluster has no agent.
			if c.helmfile == "secrets.helmfile.yaml.gotmpl" && environmentFile(t, env)["openbaoEnabled"] != true {
				continue
			}
			got := collection(t, helmfileValues(t, c.helmfile, env, c.release, outputs(env)...))
			for want := range staging {
				if !got[want] {
					t.Errorf("%s: %s does not collect %s, which staging's alerts were proved against", env, c.helmfile, want)
				}
			}
		}
	}
}
