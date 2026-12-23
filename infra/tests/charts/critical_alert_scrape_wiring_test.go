// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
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
	rendered := renderThirdPartyRelease(t, helmfile, "staging", "policy-controller", env...)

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

// The workload alerts join on kube_namespace_labels, which kube-state-metrics exports only
// for the labels its allowlist names: the managed-by label (prometheusrule-warning.yaml) and
// the environment label (prometheusrule-delivery.yaml).
func TestKubeStateMetricsExportsTheNamespaceLabelTheWorkloadAlertsJoinOn(t *testing.T) {
	values := helmfileValues(t, "cell.helmfile.yaml.gotmpl", "staging", "kube-state-metrics", append([]string{"LOOP_RUNTIME_CELL_CONTEXT=cell-0"}, stagingOutputs...)...)
	allowed, _ := dig(values, "metricLabelsAllowlist").([]any)
	var namespaces []string
	for _, a := range allowed {
		if list, ok := strings.CutPrefix(fmt.Sprint(a), "namespaces=["); ok {
			namespaces = strings.Split(strings.TrimSuffix(list, "]"), ",")
		}
	}
	for _, label := range []string{"runtime.getloopscale.com/managed-by", "runtime.getloopscale.com/environment"} {
		if !slices.Contains(namespaces, label) {
			t.Errorf("metricLabelsAllowlist = %v exports no namespace label %s", allowed, label)
		}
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
	rendered := renderThirdPartyRelease(t, "core.helmfile.yaml.gotmpl", "staging", "tempo", stagingOutputs...)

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

// Compacting blocks is Tempo's peak. At four times staging's traces it reached 681 MiB with
// these settings, and Tempo was killed with the 512 MiB it had before (#594). Go can pass its
// own limit, so the container's leaves room above it.
func TestTempoHasMemoryToCompactItsBlocks(t *testing.T) {
	const (
		compactionAtFourTimesStaging = 681 << 20
		compactionOnStaging          = 450 << 20
	)
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			rendered := renderThirdPartyRelease(t, "core.helmfile.yaml.gotmpl", env, "tempo", outputs...)
			sets := renderedObjectsOfKind(t, rendered, "StatefulSet")
			if len(sets) != 1 {
				t.Fatalf("the chart renders %d StatefulSets, want one", len(sets))
			}
			container := dig(sets[0], "spec", "template", "spec", "containers", 0)
			memory := func(kind string) int64 {
				q, err := resource.ParseQuantity(fmt.Sprint(dig(container, "resources", kind, "memory")))
				if err != nil {
					t.Fatalf("Tempo's memory in %s: %v", kind, err)
				}
				return q.Value()
			}
			limit, request := memory("limits"), memory("requests")

			var goLimit int64
			vars, _ := dig(container, "env").([]any)
			for _, v := range vars {
				if dig(v, "name") == "GOMEMLIMIT" {
					mib, found := strings.CutSuffix(fmt.Sprint(dig(v, "value")), "MiB")
					n, err := strconv.ParseInt(mib, 10, 64)
					if !found || err != nil {
						t.Fatalf("GOMEMLIMIT = %v, want whole MiB", dig(v, "value"))
					}
					goLimit = n << 20
				}
			}
			if goLimit < compactionAtFourTimesStaging {
				t.Errorf("GOMEMLIMIT is %d MiB, want at least the %d MiB a compaction took", goLimit>>20, compactionAtFourTimesStaging>>20)
			}
			if spare := limit - goLimit; spare < limit/8 {
				t.Errorf("the memory limit leaves %d MiB above GOMEMLIMIT, want an eighth of its %d MiB", spare>>20, limit>>20)
			}
			if request < compactionOnStaging {
				t.Errorf("Tempo reserves %d MiB and reaches %d MiB on staging", request>>20, compactionOnStaging>>20)
			}
		})
	}
}
