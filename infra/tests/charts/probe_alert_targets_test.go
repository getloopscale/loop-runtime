// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/VictoriaMetrics/metricsql"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// Preprod's metrics store had no series for the blackbox probes its alerts read: staging
// probed OpenBao, the edge canaries and their certificates, and preprod's values asked for
// none of it. The probes an alert needs are read from the rules, so an alert that starts
// to read a new probe job fails here until every environment scrapes it.

// probeNeeds is what the delivered alerts read from the blackbox exporter.
type probeNeeds struct {
	// jobs are the job names a probe selector, or an `up` selector on a probe job, names.
	jobs map[string][]string // job → the alerts that read it
	// anyProbe are alerts that read a probe metric from any job.
	anyProbe []string
	// tls are alerts that read a probe_ssl_* or probe_tls_* metric from any job: some probe
	// has to speak TLS.
	tls []string
}

func probeNeedsOfTheRules(t *testing.T) probeNeeds {
	t.Helper()
	dir := t.TempDir()
	renderStoreRules(t, dir)
	rules, err := alertsignals.Load(filepath.Join(dir, "rules"))
	if err != nil {
		t.Fatal(err)
	}
	selectors, err := alertsignals.Selectors(rules)
	if err != nil {
		t.Fatal(err)
	}
	needs := probeNeeds{jobs: map[string][]string{}}
	type upSelector struct{ alert, job string }
	var ups []upSelector
	for alert, list := range selectors {
		for _, s := range list {
			name, job := selectorNameAndJob(t, s)
			switch {
			case strings.HasPrefix(name, "probe_") && job != "":
				needs.jobs[job] = append(needs.jobs[job], alert)
			case strings.HasPrefix(name, "probe_"):
				needs.anyProbe = append(needs.anyProbe, alert)
				if strings.HasPrefix(name, "probe_ssl_") || strings.HasPrefix(name, "probe_tls_") {
					needs.tls = append(needs.tls, alert)
				}
			case name == "up" && job != "":
				ups = append(ups, upSelector{alert, job})
			}
		}
	}
	for _, u := range ups {
		if _, probed := needs.jobs[u.job]; probed {
			needs.jobs[u.job] = append(needs.jobs[u.job], u.alert)
		}
	}
	if len(needs.jobs) == 0 || len(needs.tls) == 0 {
		t.Fatalf("the rules read no probe job or no probe certificate (%v); the parsing is wrong", needs)
	}
	return needs
}

// selectorNameAndJob returns the metric name of one selector and the value of its `job`
// equality matcher, empty when it has none.
func selectorNameAndJob(t *testing.T, selector string) (name, job string) {
	t.Helper()
	expr, err := metricsql.Parse(selector)
	if err != nil {
		t.Fatalf("parse %s: %v", selector, err)
	}
	me, ok := expr.(*metricsql.MetricExpr)
	if !ok || len(me.LabelFilterss) != 1 {
		t.Fatalf("%s is not one selector", selector)
	}
	for _, f := range me.LabelFilterss[0] {
		if f.IsNegative || f.IsRegexp {
			continue
		}
		switch f.Label {
		case "__name__":
			name = f.Value
		case "job":
			job = f.Value
		}
	}
	return name, job
}

// probeScrapeJobs returns every scrape job of an environment that reaches its metrics store:
// core's Prometheus and, on staging, the store's own host.
func probeScrapeJobs(t *testing.T, env string, outputs []string) []map[string]any {
	t.Helper()
	jobs := coreScrapeJobs(t, env, outputs...)
	if env == "staging" {
		host, _ := metricsStoreFile(t, "prometheus.yml")["scrape_configs"].([]any)
		for _, j := range host {
			if job, ok := j.(map[string]any); ok {
				jobs = append(jobs, job)
			}
		}
	}
	return jobs
}

func TestEveryProbeAnAlertReadsIsScrapedInEachEnvironment(t *testing.T) {
	needs := probeNeedsOfTheRules(t)
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			exporter := helmfileValues(t, "core.helmfile.yaml.gotmpl", env, "blackbox-exporter", outputs...)
			probes := map[string]map[string]any{}
			for _, job := range probeScrapeJobs(t, env, outputs) {
				if job["metrics_path"] != "/probe" {
					continue
				}
				name := fmt.Sprint(job["job_name"])
				probes[name] = job
				module, _ := dig(job, "params", "module", 0).(string)
				if dig(exporter, "config", "modules", module) == nil {
					t.Errorf("job %s uses the module %q, which the blackbox exporter does not define", name, module)
				}
				if len(staticTargets(job)) == 0 {
					t.Errorf("job %s probes no target", name)
				}
			}

			jobs := make([]string, 0, len(needs.jobs))
			for job := range needs.jobs {
				jobs = append(jobs, job)
			}
			sort.Strings(jobs)
			for _, job := range jobs {
				if probes[job] == nil {
					alerts := slices.Compact(slices.Sorted(slices.Values(needs.jobs[job])))
					t.Errorf("%s reads the probe job %q, and %s scrapes no such job", strings.Join(alerts, ", "), job, env)
				}
			}
			if len(probes) == 0 {
				t.Errorf("%s reads probe metrics from any job, and %s runs no probe", strings.Join(needs.anyProbe, ", "), env)
			}
			verifiesTLS := false
			for _, job := range probes {
				module, _ := dig(job, "params", "module", 0).(string)
				verifiesTLS = verifiesTLS || verifiesCertificates(dig(exporter, "config", "modules", module), staticTargets(job))
			}
			if !verifiesTLS {
				t.Errorf("%s reads a probe's certificate, and no probe of %s verifies one", strings.Join(needs.tls, ", "), env)
			}
		})
	}
}

// verifiesCertificates tells whether a blackbox module, asked for these targets, checks a
// certificate a client would: an http probe of an https:// target, or a tcp probe that
// speaks TLS, without insecure_skip_verify. A probe that skips the check still reports the
// expiry, but of a certificate nobody trusts (OpenBao's).
func verifiesCertificates(module any, targets []string) bool {
	switch dig(module, "prober") {
	case "http":
		if dig(module, "http", "tls_config", "insecure_skip_verify") == true {
			return false
		}
		return slices.ContainsFunc(targets, func(target string) bool { return strings.HasPrefix(target, "https://") })
	case "tcp":
		return dig(module, "tcp", "tls") == true && dig(module, "tcp", "tls_config", "insecure_skip_verify") != true
	}
	return false
}
