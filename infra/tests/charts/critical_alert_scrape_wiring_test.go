// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Critical alerts read metrics that their component exported and no Prometheus scraped
// (#552). Each case here is one of those wires.

func TestOperatorMetricsServicesAreScraped(t *testing.T) {
	for _, operator := range []string{"app", "platform", "preview", "tenant"} {
		chart := "loop-runtime-" + operator + "-operator"
		rendered := renderChart(t, uniqueChart(t, chart), chart, nil)
		services := renderedObjectsOfKind(t, rendered, "Service")
		if len(services) != 1 {
			t.Fatalf("%s renders %d Services, want one", chart, len(services))
		}
		if got := dig(services[0], "metadata", "annotations", "prometheus.io/scrape"); got != "true" {
			t.Errorf("%s: prometheus.io/scrape = %v, want \"true\"", chart, got)
		}
		annotated := dig(services[0], "metadata", "annotations", "prometheus.io/port")
		ports, _ := dig(services[0], "spec", "ports").([]any)
		serves := slices.ContainsFunc(ports, func(p any) bool {
			return dig(p, "name") == "metrics" && fmt.Sprint(dig(p, "port")) == annotated
		})
		if !serves {
			t.Errorf("%s: the annotation sends Prometheus to port %v, which is not its metrics port: %v", chart, annotated, ports)
		}
	}
}

func TestComponentsWithCriticalAlertsAreAnnotatedForTheScrape(t *testing.T) {
	for _, tc := range []struct {
		helmfile, env, release string
		annotations            []any
		port                   string
		extraEnv               []string
	}{
		{"core.helmfile.yaml.gotmpl", "staging", "argocd", []any{"controller", "metrics", "service", "annotations"}, "8082", stagingOutputs},
		{"core.helmfile.yaml.gotmpl", "staging", "otel-collector", []any{"podAnnotations"}, "8890", stagingOutputs},
		{"cell.helmfile.yaml.gotmpl", "staging", "argo-rollouts", []any{"argo-rollouts", "controller", "podAnnotations"}, "8090", append([]string{"LOOP_RUNTIME_CELL_CONTEXT=cell-0"}, stagingOutputs...)},
	} {
		values := helmfileValues(t, tc.helmfile, tc.env, tc.release, tc.extraEnv...)
		got := dig(values, tc.annotations...)
		if dig(got, "prometheus.io/scrape") != "true" || dig(got, "prometheus.io/port") != tc.port {
			t.Errorf("%s: annotations = %v, want a scrape of port %s", tc.release, got, tc.port)
		}
	}
}

// The policy-controller chart comes from another repository and its schema accepts no pod or
// Service annotation: Helm refused the release over one and the staging deploy failed
// (#552). So this renders the pinned chart with the values the helmfile passes, and checks
// that the scrape job finds the pods the chart makes.
func TestPolicyControllerChartAcceptsOurValuesAndIsScraped(t *testing.T) {
	env := append([]string{"LOOP_RUNTIME_CELL_CONTEXT=cell-0"}, stagingOutputs...)
	const helmfile = "cell.helmfile.yaml.gotmpl"
	values, err := yaml.Marshal(helmfileValues(t, helmfile, "staging", "policy-controller", env...))
	if err != nil {
		t.Fatal(err)
	}
	rendered := renderPinnedChart(t, helmfile, "policy-controller", "cosign-system", values)

	agent := helmfileValues(t, helmfile, "staging", "prometheus-agent", env...)
	jobs, _ := dig(agent, "serverFiles", "prometheus.yml", "scrape_configs").([]any)
	i := slices.IndexFunc(jobs, func(j any) bool { return dig(j, "job_name") == "policy-controller" })
	if i < 0 {
		t.Fatal("the cell's agent has no policy-controller job")
	}
	if got := dig(jobs[i], "kubernetes_sd_configs", 0, "namespaces", "names", 0); got != "cosign-system" {
		t.Errorf("the job looks for pods in %v, want cosign-system", got)
	}
	keep := regexp.MustCompile("^(?:" + fmt.Sprint(dig(jobs[i], "relabel_configs", 0, "regex")) + ")$")
	for _, d := range renderedObjectsOfKind(t, rendered, "Deployment") {
		label := dig(d, "spec", "template", "metadata", "labels", "control-plane")
		ports, _ := dig(d, "spec", "template", "spec", "containers", 0, "ports").([]any)
		for _, p := range ports {
			if keep.MatchString(fmt.Sprintf("%v;%v", label, dig(p, "name"))) {
				return
			}
		}
	}
	t.Errorf("the job keeps %s, which matches no port of the chart's Deployments", keep)
}

// renderPinnedChart renders a release whose chart is in a remote repository, at the
// repository and version its helmfile pins. Unlike helmfileValues, it needs the network.
func renderPinnedChart(t *testing.T, helmfile, release, namespace string, values []byte) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", helmfile))
	if err != nil {
		t.Fatal(err)
	}
	pin := regexp.MustCompile(`(?m)^  - name: ` + release + `\n(?:    .*\n)*?    chart: ([^/\s]+)/(\S+)\n(?:    .*\n)*?    version: (\S+)`).FindSubmatch(raw)
	if pin == nil {
		t.Fatalf("%s pins no remote chart for %s", helmfile, release)
	}
	repo := regexp.MustCompile(`(?m)^  - name: ` + string(pin[1]) + `\n    url: (\S+)`).FindSubmatch(raw)
	if repo == nil {
		t.Fatalf("%s has no repository %s", helmfile, pin[1])
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, values, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("helm", "template", release, string(pin[2]), "--repo", string(repo[1]),
		"--version", string(pin[3]), "--namespace", namespace, "-f", file)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		_, howToRead := ClassifyRenderFailure(stderr.String())
		t.Fatalf("helm refuses %s %s with our values: %v\n%s\n\n%s", pin[2], pin[3], err, truncate(stderr.String(), 1500), howToRead)
	}
	return string(out)
}

// The workload alerts join on kube_namespace_labels, which kube-state-metrics exports only
// for the labels its allowlist names.
func TestKubeStateMetricsExportsTheNamespaceLabelTheWorkloadAlertsJoinOn(t *testing.T) {
	values := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "staging", "kube-state-metrics", append([]string{"LOOP_RUNTIME_CELL_CONTEXT=cell-0"}, stagingOutputs...)...)
	allowed, _ := dig(values, "metricLabelsAllowlist").([]any)
	if !slices.Contains(allowed, any("namespaces=[runtime.getloopscale.com/managed-by]")) {
		t.Errorf("metricLabelsAllowlist = %v", allowed)
	}
}

// The collector exported traces to a Service that does not exist and Grafana read Tempo on a
// port it does not serve, so every trace on staging was lost.
func TestTracesReachTheTempoThatIsInstalled(t *testing.T) {
	// The chart's Service, whose ports its templates fix.
	const queryPort, otlpPort = "3100", "4317"
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", "core.helmfile.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	release := regexp.MustCompile(`(?m)^  - name: tempo\n    namespace: (\S+)`).FindSubmatch(raw)
	if release == nil {
		t.Fatal("core.helmfile.yaml.gotmpl has no tempo release")
	}
	host := "tempo." + string(release[1]) + ".svc"

	collector := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "otel-collector", stagingOutputs...)
	if got := dig(collector, "config", "exporters", "otlp/tempo", "endpoint"); got != host+":"+otlpPort {
		t.Errorf("the collector exports to %v, and Tempo is %s:%s", got, host, otlpPort)
	}

	grafana := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "grafana", stagingOutputs...)
	b, err := yaml.Marshal(dig(grafana, "datasources"))
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range regexp.MustCompile(`url: (\S*tempo\S*)`).FindAllStringSubmatch(string(b), -1) {
		parsed, err := url.Parse(u[1])
		if err != nil || !strings.HasPrefix(parsed.Hostname(), host) || parsed.Port() != queryPort {
			t.Errorf("Grafana reads Tempo at %s, and it answers at %s:%s", u[1], host, queryPort)
		}
		return
	}
	t.Error("Grafana has no Tempo data source")
}

// Tempo was killed over its memory limit each time it completed a 30 minute block (#594). A
// key the chart does not read changes nothing, so this reads what the pinned chart renders.
func TestTempoCompletesItsBlocksWithinItsMemoryLimit(t *testing.T) {
	const helmfile = "core.helmfile.yaml.gotmpl"
	values, err := yaml.Marshal(helmfileValues(t, helmfile, "staging", "tempo", stagingOutputs...))
	if err != nil {
		t.Fatal(err)
	}
	rendered := renderPinnedChart(t, helmfile, "tempo", "monitoring", values)

	var config struct {
		Ingester struct {
			MaxBlockDuration time.Duration `yaml:"max_block_duration"`
		} `yaml:"ingester"`
	}
	for _, cm := range renderedObjectsOfKind(t, rendered, "ConfigMap") {
		if raw, ok := dig(cm, "data", "tempo.yaml").(string); ok {
			if err := yaml.Unmarshal([]byte(raw), &config); err != nil {
				t.Fatal(err)
			}
		}
	}
	if d := config.Ingester.MaxBlockDuration; d <= 0 || d > 10*time.Minute {
		t.Errorf("Tempo's max_block_duration = %v, want at most 10m: a longer block does not fit in its memory", d)
	}
	sets := renderedObjectsOfKind(t, rendered, "StatefulSet")
	if len(sets) != 1 {
		t.Fatalf("the chart renders %d StatefulSets, want one", len(sets))
	}
	args, _ := dig(sets[0], "spec", "template", "spec", "containers", 0, "args").([]any)
	if !slices.Contains(args, any("-mem-ballast-size-mbs=0")) {
		t.Errorf("Tempo's args = %v, want no memory ballast", args)
	}
}
