// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every consumer that queries Prometheus reads the environment's metrics store. The
// Prometheus of each cluster runs in agent mode (../helm/monitoring/values-prometheus-agent.yaml):
// it writes its samples to the store and answers no query, so a consumer pointed at it
// gets an error for every query. Preprod's API did exactly that (#919): every project
// metric answered 502 and replicas_ready never appeared.
//
// The test reads which releases are agents and which are stores from the values each
// release renders, not from a list of names, so a renamed or added Prometheus is covered.

// releaseValues is the merged values helmfile hands to one release.
type releaseValues struct {
	namespace, name string
	values          map[string]any
	raw             string
}

// installedReleaseValues returns the values of every release a helmfile installs in one
// environment. Releases the environment does not install are left out, their values
// files may not exist there (the standalone environments run the API from Tilt), and so
// are the ones that do not render today (notRendered, #605).
func installedReleaseValues(t *testing.T, helmfile, env string, extraEnv []string) []releaseValues {
	t.Helper()
	out := helmfileRun(t, extraEnv, "-f", "infra/helmfile/"+helmfile, "-e", env, "list", "--output=json")
	var listed []listedRelease
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("decode helmfile list output: %v\n%s", err, truncate(out, 500))
	}
	args := []string{"-f", "infra/helmfile/" + helmfile, "-e", env}
	for _, r := range listed {
		if r.Installed && !slices.Contains(notRendered[env], r.Name) {
			args = append(args, "--selector", "name="+r.Name+",namespace="+r.Namespace)
		}
	}
	if len(args) == 4 {
		t.Fatalf("%s installs no release in %s; the assertions would pass vacuously", helmfile, env)
	}
	var releases []releaseValues
	for key, values := range allReleaseValuesWith(t, extraEnv, args...) {
		namespace, name, _ := strings.Cut(key, "/")
		object, _ := values.(map[string]any)
		raw, err := yaml.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, releaseValues{namespace: namespace, name: name, values: object, raw: string(raw)})
	}
	return releases
}

func isPrometheusAgent(values map[string]any) bool {
	flags, _ := dig(values, "server", "defaultFlagsOverride").([]any)
	return containsAny(flags, "--enable-feature=agent")
}

func isRemoteWriteReceiver(values map[string]any) bool {
	flags, _ := dig(values, "server", "extraFlags").([]any)
	return !isPrometheusAgent(values) && containsAny(flags, "web.enable-remote-write-receiver")
}

// prometheusServerService is the name of the Service the prometheus-community/prometheus
// chart (25.x, helper prometheus.server.fullname) renders for its server.
func prometheusServerService(release string, values map[string]any) string {
	if name, _ := dig(values, "server", "fullnameOverride").(string); name != "" {
		return name
	}
	component, _ := dig(values, "server", "name").(string)
	if component == "" {
		component = "server"
	}
	chartName, _ := values["nameOverride"].(string)
	if chartName == "" {
		chartName = "prometheus"
	}
	if strings.Contains(release, chartName) {
		return release + "-" + component
	}
	return release + "-" + chartName + "-" + component
}

// storeQueryURLs lists the addresses consumers may query: each in-cluster store release,
// and each Service a release points at a store outside the clusters (a Service with an
// EndpointSlice of its own name in extraManifests).
func storeQueryURLs(t *testing.T, releases []releaseValues) map[string]bool {
	t.Helper()
	urls := map[string]bool{}
	for _, r := range releases {
		if isRemoteWriteReceiver(r.values) {
			urls[fmt.Sprintf("http://%s.%s.svc.cluster.local:%v", prometheusServerService(r.name, r.values), r.namespace,
				dig(r.values, "server", "service", "servicePort"))] = true
		}
		manifests, _ := r.values["extraManifests"].([]any)
		services := map[string]any{}
		slices := map[string]bool{}
		for _, m := range manifests {
			var object map[string]any
			if err := yaml.Unmarshal([]byte(fmt.Sprint(m)), &object); err != nil {
				continue
			}
			name, _ := dig(object, "metadata", "name").(string)
			switch object["kind"] {
			case "Service":
				services[name] = dig(object, "spec", "ports", 0, "port")
			case "EndpointSlice":
				if svc, _ := dig(object, "metadata", "labels", "kubernetes.io/service-name").(string); svc != "" {
					slices[svc] = true
				}
			}
		}
		for name, port := range services {
			if slices[name] {
				urls[fmt.Sprintf("http://%s.%s.svc.cluster.local:%v", name, r.namespace, port)] = true
			}
		}
	}
	return urls
}

// queryConsumers are the values that name a Prometheus to query, by release.
var queryConsumers = map[string][][]any{
	"loop-runtime-api": {{"dataPlanePoller", "prometheusUrl"}, {"config", "loopRuntimePrometheusAddress"}},
	"loop-console":     {{"config", "prometheusUrl"}},
	"opencost":         {{"opencost", "opencost", "prometheus", "external", "url"}},
}

func TestNoConsumerQueriesAPrometheusAgent(t *testing.T) {
	for _, env := range helmfileEnvironments(t) {
		t.Run(env, func(t *testing.T) {
			// What a sync reads between the clusters' syncs; none of it is a secret.
			outputs := append(uniqueEnvOutputs(env),
				"LOOP_RUNTIME_LOKI_ALB_DNS_NAME=internal-loki-test.us-east-1.elb.amazonaws.com",
				"LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME=internal-metrics-store-test.us-east-1.elb.amazonaws.com",
				// drill's third-party releases read its managed database and cache outputs.
				"GITEA_HOST=gitea-db.render-test.example", "GITEA_PORT=5432", "GITEA_DB=gitea", "GITEA_USER=gitea",
				"GITEA_PASSWORD=render-test", "GITEA_REDIS_HOST=gitea-redis.render-test.example", "GITEA_REDIS_PORT=6379",
				"GITEA_REDIS_PASSWORD=render-test", "HYDRA_DSN=postgres://render-test/hydra", "KRATOS_DSN=postgres://render-test/kratos")
			for _, helmfile := range []string{"core.helmfile.yaml.gotmpl", "build.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl"} {
				if !installsHelmfile(t, env, helmfile) {
					continue
				}
				releases := installedReleaseValues(t, helmfile, env, outputs)

				// No release names the Service of an agent of its own cluster.
				for _, agent := range releases {
					if !isPrometheusAgent(agent.values) {
						continue
					}
					service := prometheusServerService(agent.name, agent.values)
					pattern := regexp.MustCompile(`(^|[/"'\s=@])` + regexp.QuoteMeta(service) + `(\.` + regexp.QuoteMeta(agent.namespace) + `\b|:[0-9])`)
					for _, r := range releases {
						if r.name == agent.name && r.namespace == agent.namespace {
							continue
						}
						if match := pattern.FindString(r.raw); match != "" {
							t.Errorf("%s: %s/%s queries %q, the Service of %s/%s, a Prometheus agent that answers no query",
								helmfile, r.namespace, r.name, strings.TrimSpace(match), agent.namespace, agent.name)
						}
					}
				}

				if helmfile != "core.helmfile.yaml.gotmpl" {
					continue
				}
				stores := storeQueryURLs(t, releases)
				if len(stores) == 0 {
					t.Fatalf("core renders no metrics store to query")
				}
				for _, r := range releases {
					for _, path := range queryConsumers[r.name] {
						got, _ := dig(r.values, path...).(string)
						required := r.name == "loop-runtime-api" && path[0] == "dataPlanePoller" || r.name == "opencost"
						if got == "" && !required {
							continue
						}
						if !stores[got] {
							t.Errorf("%s %v = %q, want the metrics store (%v)", r.name, path, got, sortedStoreURLs(stores))
						}
					}
					if r.name != "grafana" {
						continue
					}
					datasources, _ := dig(r.values, "datasources", "datasources.yaml", "datasources").([]any)
					for _, d := range datasources {
						if dig(d, "type") == "prometheus" && !stores[fmt.Sprint(dig(d, "url"))] {
							t.Errorf("grafana datasource %v url = %v, want the metrics store (%v)", dig(d, "name"), dig(d, "url"), sortedStoreURLs(stores))
						}
					}
				}
			}
		})
	}
}

func sortedStoreURLs(stores map[string]bool) []string {
	urls := keys(stores)
	sort.Strings(urls)
	return urls
}
