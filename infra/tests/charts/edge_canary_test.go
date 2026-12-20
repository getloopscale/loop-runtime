// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Nothing asked for a tenant app's public address, so an outage of DNS, TLS, the edge or
// the routing went unseen (#557). The canary of each cell is probed from outside, and four
// places have to agree on its host: the cell, the API's route, the edge and the probe.

func metricsStoreFile(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "staging", "metrics-store", name))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func edgeCanaryJob(t *testing.T) map[string]any {
	t.Helper()
	jobs, _ := metricsStoreFile(t, "prometheus.yml")["scrape_configs"].([]any)
	for _, j := range jobs {
		if job, _ := j.(map[string]any); job["job_name"] == "edge-canary" {
			return job
		}
	}
	t.Fatal("the staging metrics store has no edge-canary job")
	return nil
}

func stagingEnvironment(t *testing.T) (cells []string, publicSuffix string) {
	t.Helper()
	api := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-api", stagingOutputs...)
	list, _ := dig(api, "config", "edgeCanaryCells").(string)
	public, _ := dig(api, "config", "loopRuntimePublicDomain").(string)
	if list == "" || public == "" {
		t.Fatalf("the staging API gets edgeCanaryCells %q and loopRuntimePublicDomain %q", list, public)
	}
	return strings.Split(list, ","), public
}

func TestTheProbeAsksForTheCanaryOfEveryStagingCell(t *testing.T) {
	cells, public := stagingEnvironment(t)
	want := make([]string, 0, len(cells))
	for _, cell := range cells {
		want = append(want, "https://edge-canary-"+cell+"."+public)
	}
	if got := staticTargets(edgeCanaryJob(t)); !slices.Equal(got, want) {
		t.Errorf("targets = %v, want %v", got, want)
	}
}

func TestEachStagingCellServesItsCanaryUnderItsOwnHost(t *testing.T) {
	cells, _ := stagingEnvironment(t)
	for _, cell := range cells {
		env := append(slices.Clone(stagingOutputs), "LOOP_RUNTIME_CELL_CONTEXT="+cell)
		out := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "staging", "edge-canary", "infra/helm/edge-canary", env...)
		if host := "Host(`edge-canary-" + cell + ".staging.getloopscale.com`)"; !strings.Contains(out, host) {
			t.Errorf("%s does not route %s", cell, host)
		}
		if !regexp.MustCompile(`(?m)^ *- "loop-runtime edge canary ` + cell + `"$`).MatchString(out) {
			t.Errorf("the canary of %s does not answer with its cell", cell)
		}
	}
}

func TestTheProbeRefusesAnAnswerThatIsNotTheCanarys(t *testing.T) {
	name, _ := dig(edgeCanaryJob(t), "params", "module", 0).(string)
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helm", "blackbox-exporter", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	http, _ := dig(values, "config", "modules", name, "http").(map[string]any)
	if http == nil {
		t.Fatalf("the blackbox exporter has no module %q", name)
	}
	if http["fail_if_not_ssl"] != true {
		t.Error("the module accepts plain HTTP")
	}
	body, _ := dig(http, "fail_if_body_not_matches_regexp", 0).(string)
	re := regexp.MustCompile(body)
	if body == "" || !re.MatchString("loop-runtime edge canary cell-0") || re.MatchString("404 page not found") {
		t.Errorf("the body pattern %q does not tell the canary from another page", body)
	}
}

// Preprod's store is on core and has no host outside the clusters, so core's own blackbox
// exporter asks for the canaries. The same four places have to agree: the cell, the API's
// route, the edge's public domain and the probe.
func TestPreprodProbesTheCanaryOfEveryCellUnderTheAppsDomain(t *testing.T) {
	api := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "loop-runtime-api", preprodOutputs...)
	list, _ := dig(api, "config", "edgeCanaryCells").(string)
	public, _ := dig(api, "config", "loopRuntimePublicDomain").(string)
	if list == "" || public == "" {
		t.Fatalf("the preprod API gets edgeCanaryCells %q and loopRuntimePublicDomain %q", list, public)
	}
	cells := strings.Split(list, ",")
	want := make([]string, 0, len(cells))
	for _, cell := range cells {
		want = append(want, "https://edge-canary-"+cell+"."+public)
	}
	var job map[string]any
	for _, j := range coreScrapeJobs(t, "preprod", preprodOutputs...) {
		if j["job_name"] == "edge-canary" {
			job = j
		}
	}
	if job == nil {
		t.Fatal("preprod's core Prometheus has no edge-canary job")
	}
	if got := staticTargets(job); !slices.Equal(got, want) {
		t.Errorf("targets = %v, want %v", got, want)
	}
	for _, cell := range cells {
		out := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", "preprod", "edge-canary", "infra/helm/edge-canary", preprodOutputsForCell(cell)...)
		if host := "Host(`edge-canary-" + cell + ".preprod.getloopscale.com`)"; !strings.Contains(out, host) {
			t.Errorf("%s does not route %s, the host CloudFront sends the canary's requests to", cell, host)
		}
	}
}
