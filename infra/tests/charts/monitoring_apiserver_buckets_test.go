// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"regexp"
	"testing"
)

// The chart's standard scrape jobs, which a release that sets
// serverFiles."prometheus.yml".scrape_configs has to keep: Helm replaces a list instead
// of merging it.
var standardPrometheusJobs = []string{
	"prometheus",
	"kubernetes-apiservers",
	"kubernetes-nodes",
	"kubernetes-nodes-cadvisor",
	"kubernetes-service-endpoints",
	"kubernetes-service-endpoints-slow",
	"prometheus-pushgateway",
	"kubernetes-services",
	"kubernetes-pods",
	"kubernetes-pods-slow",
}

// metricDropRegexes returns the regexes of a job's metric_relabel_configs that drop by
// metric name, anchored the way Prometheus anchors them.
func metricDropRegexes(t *testing.T, job map[string]any) []*regexp.Regexp {
	t.Helper()
	var out []*regexp.Regexp
	relabels, _ := job["metric_relabel_configs"].([]any)
	for _, r := range relabels {
		sources, _ := dig(r, "source_labels").([]any)
		if dig(r, "action") != "drop" || len(sources) != 1 || sources[0] != "__name__" {
			continue
		}
		expr, _ := dig(r, "regex").(string)
		re, err := regexp.Compile("^(?:" + expr + ")$")
		if err != nil {
			t.Fatalf("job %v: metric_relabel_configs regex %q does not compile: %v", job["job_name"], expr, err)
		}
		out = append(out, re)
	}
	return out
}

// The API server's histogram buckets were 45% of the core Prometheus' head series, which
// was OOMKilled at its 2Gi limit (getloopscale/loop-runtime#465). No rule, dashboard or
// code reads them. Every Prometheus drops them at the scrape: core for its own API
// server, each remote cluster for its own, so core does not federate them either. The
// counters and the _sum and _count series stay.
func TestPrometheusDropsTheAPIServerHistogramBuckets(t *testing.T) {
	cases := []struct {
		name, helmfile, env, release string
		extraEnv                     []string
	}{
		{"core dev", "core.helmfile.yaml.gotmpl", "dev", "prometheus", nil},
		{"core staging", "core.helmfile.yaml.gotmpl", "staging", "prometheus", stagingMonitoringOutputs()},
		{"build staging", "build.helmfile.yaml.gotmpl", "staging", "prometheus-federation", stagingOutputs},
		{"cell staging", "cell.helmfile.yaml.gotmpl", "staging", "prometheus-federation", stagingOutputs},
	}
	dropped := []string{
		"apiserver_request_duration_seconds_bucket",
		"etcd_request_duration_seconds_bucket",
		"apiserver_request_sli_duration_seconds_bucket",
		"apiserver_request_body_size_bytes_bucket",
		"apiserver_watch_list_duration_seconds_bucket",
		"apiserver_response_sizes_bucket",
	}
	kept := []string{
		"apiserver_request_total",
		"apiserver_request_duration_seconds_count",
		"apiserver_request_duration_seconds_sum",
		"etcd_requests_total",
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			values := helmfileValues(t, c.helmfile, c.env, c.release, c.extraEnv...)
			list, _ := dig(values, "serverFiles", "prometheus.yml", "scrape_configs").([]any)
			jobs := map[string]map[string]any{}
			for _, j := range list {
				if job, ok := j.(map[string]any); ok {
					name, _ := job["job_name"].(string)
					jobs[name] = job
				}
			}
			for _, name := range standardPrometheusJobs {
				if jobs[name] == nil {
					t.Errorf("scrape_configs has no %s job (jobs: %d)", name, len(jobs))
				}
			}
			apiservers := jobs["kubernetes-apiservers"]
			if apiservers == nil {
				return
			}
			drops := metricDropRegexes(t, apiservers)
			matches := func(metric string) bool {
				for _, re := range drops {
					if re.MatchString(metric) {
						return true
					}
				}
				return false
			}
			for _, metric := range dropped {
				if !matches(metric) {
					t.Errorf("kubernetes-apiservers keeps %s", metric)
				}
			}
			for _, metric := range kept {
				if matches(metric) {
					t.Errorf("kubernetes-apiservers drops %s, which is not a bucket", metric)
				}
			}
			for name, job := range jobs {
				if name != "kubernetes-apiservers" && len(metricDropRegexes(t, job)) > 0 {
					t.Errorf("job %s drops metrics by name; only the API server's buckets are dropped", name)
				}
			}
		})
	}
}
