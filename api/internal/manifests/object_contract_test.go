// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"fmt"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// renderCombination is one shape of release the API can ask the renderer for.
type renderCombination struct {
	name  string
	input RenderInput
}

// renderCombinations walks every axis the renderer branches on: app type,
// autoscaling mode, progressive delivery, canary analysis, custom domain TLS
// and two apps sharing one namespace.
func renderCombinations() []renderCombination {
	scalings := map[string]*AutoscalingConfig{
		"fixed":         nil,
		"hpa":           {MinReplicas: 2, MaxReplicas: 5, TargetCPU: 70, TargetMemory: 80},
		"scale-to-zero": {MinReplicas: 0, MaxReplicas: 3},
	}
	var out []renderCombination
	for _, progressive := range []bool{true, false} {
		for _, prometheus := range []string{"", "http://prometheus.monitoring:9090"} {
			for _, edgeTLS := range []bool{false, true} {
				for scalingName, scaling := range scalings {
					for _, appType := range []string{ServiceTypeServer, ServiceTypeWorker} {
						apps := []AppManifestInput{
							{Name: "api", Type: appType, Port: 8080, ImageRef: "registry.example/api@sha256:aa", Autoscaling: scaling,
								CustomDomains: []CustomDomainInput{{Domain: "api.example.org", ID: "d1"}, {Domain: "cf.example.org", ID: "d2", CFManaged: true}}},
							{Name: "web", Type: appType, Port: 3000, ImageRef: "registry.example/web@sha256:bb", Autoscaling: scaling},
						}
						if appType == ServiceTypeWorker {
							for i := range apps {
								apps[i].CustomDomains = nil
							}
						}
						out = append(out, renderCombination{
							name: fmt.Sprintf("%s/%s/progressive=%t/prometheus=%t/edge-tls=%t", appType, scalingName, progressive, prometheus != "", edgeTLS),
							input: RenderInput{
								TenantID: "tenant-a", ProjectID: "shop", Environment: "production",
								BuildID: "build-1", ReleaseID: "release-1", BaseDomain: "apps.example.com",
								ClusterIssuerName: "letsencrypt", Plan: "pro", AppRequestBodyLimit: 32 << 20,
								ProgressiveDelivery: progressive, PrometheusAddress: prometheus, CustomDomainTLSAtEdge: edgeTLS,
								Apps: apps,
							},
						})
					}
				}
			}
		}
	}
	return out
}

// Every object every real render produces is a kind the type matrix knows, at
// the API version the matrix pins, written by the renderer.
func TestEveryRenderedObjectHasAContract(t *testing.T) {
	for _, c := range renderCombinations() {
		docs, err := RenderDocs(c.input)
		if err != nil {
			t.Fatalf("%s: render: %v", c.name, err)
		}
		for _, doc := range docs {
			id, gvk, err := IdentifyDocument([]byte(doc.YAML))
			if err != nil {
				t.Fatalf("%s: %s %s: %v", c.name, doc.Kind, doc.Name, err)
			}
			contract, ok := ContractFor(gvk.GroupKind())
			if !ok {
				t.Fatalf("%s: %s has no contract", c.name, gvk)
			}
			if contract.Version != gvk.Version {
				t.Errorf("%s: %s rendered at %s, the matrix pins %s", c.name, gvk.GroupKind(), gvk.Version, contract.Version)
			}
			if contract.Origin != OriginRenderer {
				t.Errorf("%s: %s is rendered, but the matrix says its origin is %s", c.name, gvk.GroupKind(), contract.Origin)
			}
			if doc.Kind != id.Kind || doc.Name != id.Name || doc.Namespace != id.Namespace {
				t.Errorf("%s: K8sDoc says %s %s/%s, the document is %s %s/%s", c.name, doc.Kind, doc.Namespace, doc.Name, id.Kind, id.Namespace, id.Name)
			}
		}
	}
}

// No two objects of one render are the same object, so one app never
// overwrites another's.
func TestRenderNeverProducesTheSameObjectTwice(t *testing.T) {
	for _, c := range renderCombinations() {
		docs, err := RenderDocs(c.input)
		if err != nil {
			t.Fatalf("%s: render: %v", c.name, err)
		}
		seen := map[ObjectIdentity]bool{}
		for _, doc := range docs {
			id, _, err := IdentifyDocument([]byte(doc.YAML))
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if seen[id] {
				t.Errorf("%s: %s rendered twice", c.name, id)
			}
			seen[id] = true
		}
	}
}

// A workload with an autoscaler leaves spec.replicas to it: a declared value
// would fight the autoscaler on every apply.
func TestAutoscaledWorkloadsDoNotDeclareReplicas(t *testing.T) {
	for _, c := range renderCombinations() {
		if c.input.Apps[0].Autoscaling == nil {
			continue
		}
		docs, err := RenderDocs(c.input)
		if err != nil {
			t.Fatalf("%s: render: %v", c.name, err)
		}
		for _, doc := range docs {
			if doc.Kind != "Deployment" && doc.Kind != "Rollout" {
				continue
			}
			var w struct {
				Spec map[string]any `json:"spec"`
			}
			if err := yaml.Unmarshal([]byte(doc.YAML), &w); err != nil {
				t.Fatal(err)
			}
			if _, declared := w.Spec["replicas"]; declared {
				t.Errorf("%s: %s %s declares spec.replicas = %v beside its autoscaler", c.name, doc.Kind, doc.Name, w.Spec["replicas"])
			}
		}
	}
}

// A workload without an autoscaler keeps the replicas it asked for.
func TestFixedWorkloadsDeclareTheirReplicas(t *testing.T) {
	docs, err := RenderDocs(RenderInput{
		TenantID: "t", ProjectID: "p", Environment: "e", BaseDomain: "apps.example.com",
		ClusterIssuerName: "le", Plan: "pro", AppRequestBodyLimit: 1 << 20, ProgressiveDelivery: true,
		Apps: []AppManifestInput{{Name: "api", Port: 8080, ImageRef: "r/api:1", Replicas: 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range docs {
		if doc.Kind == "Rollout" && !strings.Contains(doc.YAML, "\n  replicas: 3\n") {
			t.Errorf("Rollout lost its 3 replicas:\n%s", doc.YAML)
		}
	}
}

// The identity of an object comes from its structured fields, whatever the
// layout of the YAML, and two spellings of one object are one object.
func TestObjectIdentityIsIndependentOfYAMLLayout(t *testing.T) {
	longAnnotations := strings.Repeat("    note-x: value\n", 40)
	reordered := "metadata:\n  annotations:\n" + longAnnotations + "  namespace: ns-a\n  name: shop-api\nspec: {}\nkind: Service\napiVersion: v1\n"
	id, gvk, err := IdentifyDocument([]byte(reordered))
	if err != nil {
		t.Fatalf("reordered document: %v", err)
	}
	want := ObjectIdentity{Group: "", Resource: "services", Kind: "Service", Namespace: "ns-a", Name: "shop-api"}
	if id != want || gvk.Version != "v1" {
		t.Errorf("identity = %+v (version %s), want %+v (v1)", id, gvk.Version, want)
	}

	v2 := "apiVersion: autoscaling/v2\nkind: HorizontalPodAutoscaler\nmetadata:\n  name: shop-api\n  namespace: ns-a\n"
	v1 := "kind: HorizontalPodAutoscaler\nmetadata: {namespace: ns-a, name: shop-api}\napiVersion: autoscaling/v1\n"
	if _, err := CheckUniqueObjects([]K8sDoc{{YAML: v2}, {YAML: v1}}); err == nil {
		t.Error("two API versions of one HorizontalPodAutoscaler were accepted as two objects")
	}
}

// A document the matrix cannot identify is refused, never guessed at.
func TestUnidentifiableDocumentsAreRefused(t *testing.T) {
	cases := map[string]string{
		"unknown kind":             "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w, namespace: ns}\n",
		"no name":                  "apiVersion: v1\nkind: Service\nmetadata: {namespace: ns}\n",
		"no namespace":             "apiVersion: v1\nkind: Service\nmetadata: {name: s}\n",
		"no api version":           "kind: Service\nmetadata: {name: s, namespace: ns}\n",
		"two documents":            "apiVersion: v1\nkind: Service\nmetadata: {name: a, namespace: ns}\n---\napiVersion: v1\nkind: Service\nmetadata: {name: b, namespace: ns}\n",
		"not a mapping":            "- a\n- b\n",
		"kind at a wrong group":    "apiVersion: apps/v1\nkind: Service\nmetadata: {name: s, namespace: ns}\n",
		"version the matrix lacks": "apiVersion: argoproj.io/v1beta9\nkind: Rollout\nmetadata: {name: s, namespace: ns}\n",
	}
	for name, body := range cases {
		if id, _, err := IdentifyDocument([]byte(body)); err == nil {
			t.Errorf("%s: accepted as %s", name, id)
		}
	}
}
