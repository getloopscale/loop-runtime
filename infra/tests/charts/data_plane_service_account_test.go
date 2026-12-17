// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A data-plane service that reaches AWS (loopstore and its S3 bucket) does it with the web
// identity of a service account of its own (IRSA), never with a long-lived key. The others keep
// running on the namespace's default service account, which carries no role.
const dataPlaneWithRole = dataPlaneValues + `
serviceAccount:
  create: true
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/example-core-loopstore
`

func rawMap(t *testing.T, d workloadDoc) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(d.raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDataPlaneServiceRunsOnAServiceAccountCarryingItsRole(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneWithRole)

	sa := rawMap(t, findDoc(t, docs, "ServiceAccount", "loop-runtime-memory"))
	if got := dig(sa, "metadata", "annotations", "eks.amazonaws.com/role-arn"); got != "arn:aws:iam::123456789012:role/example-core-loopstore" {
		t.Errorf("role annotation = %v", got)
	}
	pod := dig(rawMap(t, findDoc(t, docs, "Deployment", "loop-runtime-memory")), "spec", "template", "spec").(map[string]any)
	if pod["serviceAccountName"] != "loop-runtime-memory" {
		t.Errorf("serviceAccountName = %v, want loop-runtime-memory", pod["serviceAccountName"])
	}
	// The identity webhook projects a token of its own; the API token stays out of the pod.
	if pod["automountServiceAccountToken"] != false {
		t.Errorf("automountServiceAccountToken = %v, want false", pod["automountServiceAccountToken"])
	}
}

// loopdatabases asks for restores of customer databases by creating DatabaseRestore objects
// (getloopscale/loop-runtime#271), so its pod carries its service account's API token. That
// account may create those objects and nothing else (infra/helm/platform-postgres
// databaseRestore.requesters).
const dataPlaneWithAPIToken = dataPlaneValues + `
serviceAccount:
  create: true
  kubernetesAPI: true
`

func TestDataPlaneServiceMountsTheAPITokenOnlyWhenItCallsTheAPI(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneWithAPIToken)

	pod := dig(rawMap(t, findDoc(t, docs, "Deployment", "loop-runtime-memory")), "spec", "template", "spec").(map[string]any)
	if pod["serviceAccountName"] != "loop-runtime-memory" || pod["automountServiceAccountToken"] != true {
		t.Errorf("serviceAccountName = %v, automountServiceAccountToken = %v, want loop-runtime-memory and true",
			pod["serviceAccountName"], pod["automountServiceAccountToken"])
	}
	if got := rawMap(t, findDoc(t, docs, "ServiceAccount", "loop-runtime-memory"))["automountServiceAccountToken"]; got != true {
		t.Errorf("service account automountServiceAccountToken = %v, want true", got)
	}
}

func TestDataPlaneServiceCreatesNoServiceAccountByDefault(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneValues)

	for _, d := range docs {
		if d.obj.Kind == "ServiceAccount" {
			t.Errorf("rendered ServiceAccount %s without being asked to", d.obj.Metadata.Name)
		}
	}
	pod := dig(rawMap(t, findDoc(t, docs, "Deployment", "loop-runtime-memory")), "spec", "template", "spec").(map[string]any)
	if _, ok := pod["serviceAccountName"]; ok {
		t.Errorf("serviceAccountName = %v, want the namespace default", pod["serviceAccountName"])
	}
}

// loopstore in header mode trusts the tenant header of whoever reaches it, so only loop-console
// may reach it: a NetworkPolicy admits the named callers on the app port and nothing else.
const dataPlaneOnlyFromConsole = dataPlaneValues + `
networkPolicy:
  enabled: true
  allowFrom:
    - namespace: loop-runtime-system
      podLabels:
        app.kubernetes.io/name: loop-console
`

func TestDataPlaneServiceAdmitsOnlyTheCallersItNames(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneOnlyFromConsole)

	np := rawMap(t, findDoc(t, docs, "NetworkPolicy", "loop-runtime-memory"))
	if got := dig(np, "spec", "podSelector", "matchLabels", "app.kubernetes.io/name"); got != "loop-runtime-memory" {
		t.Errorf("podSelector = %v, want the service's pods", got)
	}
	ingress, _ := dig(np, "spec", "ingress").([]any)
	if len(ingress) != 1 {
		t.Fatalf("ingress rules = %d, want 1", len(ingress))
	}
	from, _ := dig(ingress[0].(map[string]any), "from").([]any)
	if len(from) != 1 {
		t.Fatalf("from = %v, want one peer", from)
	}
	peer := from[0].(map[string]any)
	if got := dig(peer, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); got != "loop-runtime-system" {
		t.Errorf("peer namespace = %v", got)
	}
	if got := dig(peer, "podSelector", "matchLabels", "app.kubernetes.io/name"); got != "loop-console" {
		t.Errorf("peer pods = %v", got)
	}
	ports, _ := dig(ingress[0].(map[string]any), "ports").([]any)
	if len(ports) != 1 || dig(ports[0].(map[string]any), "port") != 8080 {
		t.Errorf("ports = %v, want only the app port 8080", ports)
	}
}

func TestDataPlaneServiceHasNoNetworkPolicyByDefault(t *testing.T) {
	for _, d := range renderDataPlane(t, dataPlaneValues) {
		if d.obj.Kind == "NetworkPolicy" {
			t.Errorf("rendered NetworkPolicy %s without being asked to", d.obj.Metadata.Name)
		}
	}
}

// loopdatabases reads plan limits from and posts events to loop-runtime-api, which knows it by
// a token of its service account for the API's audience (getloopscale/loop-databases#18). The
// kubelet projects that token and rotates it; the API token for the cluster stays out.
const dataPlaneWithAudienceToken = dataPlaneValues + `
serviceAccount:
  create: true
  projectedTokens:
    - name: platform-api
      audience: loop-runtime-api
      mountPath: /var/run/secrets/loopscale/platform-api
`

func TestDataPlaneServiceProjectsATokenForTheAudienceItCalls(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneWithAudienceToken)

	pod := dig(rawMap(t, findDoc(t, docs, "Deployment", "loop-runtime-memory")), "spec", "template", "spec").(map[string]any)
	if pod["automountServiceAccountToken"] != false {
		t.Errorf("automountServiceAccountToken = %v, want false: the projected token is the only one", pod["automountServiceAccountToken"])
	}
	var source map[string]any
	for _, v := range pod["volumes"].([]any) {
		if vol := v.(map[string]any); vol["name"] == "token-platform-api" {
			source = vol
		}
	}
	if source == nil {
		t.Fatalf("no volume token-platform-api in %v", pod["volumes"])
	}
	token := dig(source, "projected", "sources").([]any)[0].(map[string]any)["serviceAccountToken"].(map[string]any)
	if token["audience"] != "loop-runtime-api" || token["path"] != "token" || token["expirationSeconds"] != 3600 {
		t.Errorf("serviceAccountToken = %v, want audience loop-runtime-api, path token, one hour", token)
	}
	for _, c := range pod["containers"].([]any) {
		container := c.(map[string]any)
		mounted := false
		for _, m := range container["volumeMounts"].([]any) {
			mount := m.(map[string]any)
			if mount["name"] == "token-platform-api" && mount["mountPath"] == "/var/run/secrets/loopscale/platform-api" && mount["readOnly"] == true {
				mounted = true
			}
		}
		if !mounted {
			t.Errorf("container %v does not mount token-platform-api read only at /var/run/secrets/loopscale/platform-api", container["name"])
		}
	}
}

func TestDataPlaneServiceRefusesAProjectedTokenWithoutItsOwnAccount(t *testing.T) {
	_, err := renderDataPlaneE(t, dataPlaneValues+`
serviceAccount:
  projectedTokens:
    - { name: platform-api, audience: loop-runtime-api, mountPath: /var/run/secrets/loopscale/platform-api }
`)
	if err == nil || !strings.Contains(err.Error(), "serviceAccount.create") {
		t.Errorf("render = %v, want a refusal naming serviceAccount.create: the namespace's default account is no identity", err)
	}
}

// A service that serves its own counters (loopdatabases' size cap on GET /metrics) is scraped by
// the Prometheus of its cluster, whose kubernetes-service-endpoints job keeps the Services that
// ask for it with the prometheus.io annotations.
func TestDataPlaneServiceAsksToBeScrapedWhenItServesMetrics(t *testing.T) {
	docs := renderDataPlane(t, dataPlaneValues+`
metrics:
  path: /metrics
`)
	annotations, _ := dig(rawMap(t, findDoc(t, docs, "Service", "loop-runtime-memory")), "metadata", "annotations").(map[string]any)
	want := map[string]any{"prometheus.io/scrape": "true", "prometheus.io/path": "/metrics", "prometheus.io/port": "8080"}
	for k, v := range want {
		if annotations[k] != v {
			t.Errorf("Service annotation %s = %v, want %v", k, annotations[k], v)
		}
	}

	plain := renderDataPlane(t, dataPlaneValues)
	if a := dig(rawMap(t, findDoc(t, plain, "Service", "loop-runtime-memory")), "metadata", "annotations"); a != nil {
		t.Errorf("a service without metrics.path asks to be scraped: %v", a)
	}
}
