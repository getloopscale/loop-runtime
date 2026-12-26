// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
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
			info, ok := KindFor(gvk.GroupKind())
			if !ok {
				t.Fatalf("%s: %s is not registered", c.name, gvk)
			}
			if info.Version != gvk.Version {
				t.Errorf("%s: %s rendered at %s, the matrix pins %s", c.name, gvk.GroupKind(), gvk.Version, info.Version)
			}
			contract, ok := ContractFor(gvk.GroupKind(), ProducerRenderer)
			if !ok || contract.Origin != OriginRenderer {
				t.Errorf("%s: %s is rendered, but the matrix has no renderer contract for it", c.name, gvk.GroupKind())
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
}

// Two API versions of one HorizontalPodAutoscaler are each valid and are one
// object, so a set that holds both is refused as a duplicate.
func TestTwoVersionsOfOneObjectAreOneObject(t *testing.T) {
	v2 := "apiVersion: autoscaling/v2\nkind: HorizontalPodAutoscaler\nmetadata:\n  name: shop-api\n  namespace: ns-a\n"
	v1 := "kind: HorizontalPodAutoscaler\nmetadata: {namespace: ns-a, name: shop-api}\napiVersion: autoscaling/v1\n"
	idV2, gvkV2, err := IdentifyDocument([]byte(v2))
	if err != nil {
		t.Fatalf("autoscaling/v2: %v", err)
	}
	idV1, gvkV1, err := IdentifyDocument([]byte(v1))
	if err != nil {
		t.Fatalf("autoscaling/v1: %v", err)
	}
	if gvkV2.Version != "v2" || gvkV1.Version != "v1" {
		t.Errorf("versions = %s and %s, want v2 and v1", gvkV2.Version, gvkV1.Version)
	}
	if idV2 != idV1 {
		t.Fatalf("identities differ: %s and %s", idV2, idV1)
	}
	if _, err := CheckUniqueObjects([]K8sDoc{{YAML: v2}, {YAML: v1}}); !errors.Is(err, ErrDuplicateObject) {
		t.Errorf("CheckUniqueObjects = %v, want ErrDuplicateObject", err)
	}
}

// RenderDocs refuses a release whose apps would render one object twice and
// returns nothing, so no document of it is ever applied.
func TestRenderDocsRefusesTheSameObjectTwice(t *testing.T) {
	input := renderCombinations()[0].input
	input.Apps = []AppManifestInput{
		{Name: "api", Type: ServiceTypeServer, Port: 8080, ImageRef: "registry.example/api@sha256:aa"},
		{Name: "api", Type: ServiceTypeServer, Port: 9090, ImageRef: "registry.example/api@sha256:bb"},
	}
	docs, err := RenderDocs(input)
	if !errors.Is(err, ErrDuplicateObject) {
		t.Fatalf("RenderDocs error = %v, want ErrDuplicateObject", err)
	}
	if docs != nil {
		t.Errorf("RenderDocs returned %d documents with the error", len(docs))
	}
}

// A document the matrix cannot identify is refused, never guessed at.
func TestUnidentifiableDocumentsAreRefused(t *testing.T) {
	cases := map[string]string{
		"unknown kind":                   "apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: w, namespace: ns}\n",
		"no name":                        "apiVersion: v1\nkind: Service\nmetadata: {namespace: ns}\n",
		"no namespace":                   "apiVersion: v1\nkind: Service\nmetadata: {name: s}\n",
		"no api version":                 "kind: Service\nmetadata: {name: s, namespace: ns}\n",
		"two documents":                  "apiVersion: v1\nkind: Service\nmetadata: {name: a, namespace: ns}\n---\napiVersion: v1\nkind: Service\nmetadata: {name: b, namespace: ns}\n",
		"not a mapping":                  "- a\n- b\n",
		"kind at a wrong group":          "apiVersion: apps/v1\nkind: Service\nmetadata: {name: s, namespace: ns}\n",
		"version the matrix lacks":       "apiVersion: argoproj.io/v1beta9\nkind: Rollout\nmetadata: {name: s, namespace: ns}\n",
		"separator followed by a tab":    "apiVersion: v1\nkind: Service\nmetadata: {name: a, namespace: ns}\n---\t# next\napiVersion: v1\nkind: Service\nmetadata: {name: b, namespace: ns}\n",
		"separator after a comment line": "# lead\napiVersion: v1\nkind: Service\nmetadata: {name: a, namespace: ns}\n--- !!map\napiVersion: v1\nkind: Service\nmetadata: {name: b, namespace: ns}\n",
		"duplicate metadata.name":        "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n  namespace: ns\n  name: b\n",
		"duplicate kind":                 "apiVersion: v1\nkind: Service\nkind: Secret\nmetadata: {name: a, namespace: ns}\n",
		"kind in another case":           "apiVersion: v1\nKind: Service\nmetadata: {name: a, namespace: ns}\n",
		"metadata in another case":       "apiVersion: v1\nkind: Service\nMetadata: {name: a, namespace: ns}\n",
		"name is a number":               "apiVersion: v1\nkind: Service\nmetadata: {name: 123, namespace: ns}\n",
		"name is a list":                 "apiVersion: v1\nkind: Service\nmetadata: {name: [a], namespace: ns}\n",
		"namespace is a boolean":         "apiVersion: v1\nkind: Service\nmetadata: {name: a, namespace: true}\n",
		"kind is a mapping":              "apiVersion: v1\nkind: {name: Service}\nmetadata: {name: a, namespace: ns}\n",
	}
	for name, body := range cases {
		if id, _, err := IdentifyDocument([]byte(body)); err == nil {
			t.Errorf("%s: accepted as %s", name, id)
		}
	}
}

// expectedContract is the policy the cell operator applies to a kind from one
// producer, written out independently of the matrix.
type expectedContract struct {
	origin   ObjectOrigin
	apply    ApplyPolicy
	health   HealthRule
	deletion DeletionRule
	recreate bool
}

type contractKey struct {
	gk       schema.GroupKind
	producer Producer
}

func gk(group, kind string) schema.GroupKind { return schema.GroupKind{Group: group, Kind: kind} }

var wantContracts = map[contractKey]expectedContract{
	{gk("apps", "Deployment"), ProducerRenderer}:                     {OriginRenderer, ApplyServerSide, HealthDeploymentAvailable, DeleteBackground, true},
	{gk("argoproj.io", "Rollout"), ProducerRenderer}:                 {OriginRenderer, ApplyServerSide, HealthRolloutHealthy, DeleteBackground, true},
	{gk("", "Service"), ProducerRenderer}:                            {OriginRenderer, ApplyServerSide, HealthExists, DeleteBackground, true},
	{gk("keda.sh", "ScaledObject"), ProducerRenderer}:                {OriginRenderer, ApplyServerSide, HealthScaledObjectReady, DeleteBackground, false},
	{gk("http.keda.sh", "InterceptorRoute"), ProducerRenderer}:       {OriginRenderer, ApplyServerSide, HealthInterceptorRouteServing, DeleteBackground, false},
	{gk("autoscaling", "HorizontalPodAutoscaler"), ProducerRenderer}: {OriginRenderer, ApplyServerSide, HealthExists, DeleteBackground, false},
	{gk("traefik.io", "IngressRoute"), ProducerRenderer}:             {OriginRenderer, ApplyServerSide, HealthExists, DeleteBackground, false},
	{gk("traefik.io", "Middleware"), ProducerRenderer}:               {OriginRenderer, ApplyServerSide, HealthExists, DeleteBackground, false},
	{gk("traefik.io", "TraefikService"), ProducerRenderer}:           {OriginRenderer, ApplyServerSide, HealthExists, DeleteBackground, false},
	{gk("cert-manager.io", "Certificate"), ProducerRenderer}:         {OriginRenderer, ApplyServerSide, HealthCertificateReady, DeleteBackground, false},
	{gk("argoproj.io", "AnalysisTemplate"), ProducerRenderer}:        {OriginRenderer, ApplyServerSide, HealthExists, DeleteBackground, false},
	{gk("policy", "PodDisruptionBudget"), ProducerRenderer}:          {OriginRenderer, ApplyServerSide, HealthExists, DeleteBackground, false},
	{gk("batch", "Job"), ProducerRenderer}:                           {OriginRenderer, ApplyCreateOnly, HealthJobTerminal, DeleteForegroundNoPods, false},

	{gk("networking.k8s.io", "NetworkPolicy"), ProducerEnvironmentController}: {OriginPlatformController, ApplyNone, HealthNotChecked, DeleteNever, false},
	{gk("", "ConfigMap"), ProducerEnvironmentController}:                      {OriginPlatformController, ApplyNone, HealthNotChecked, DeleteNever, false},
	{gk("external-secrets.io", "ExternalSecret"), ProducerSecretSync}:         {OriginPlatformController, ApplyNone, HealthNotChecked, DeleteNever, false},

	{gk("apps", "ReplicaSet"), ProducerKubernetes}:                     {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
	{gk("apps", "ReplicaSet"), ProducerRollouts}:                       {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
	{gk("", "Pod"), ProducerKubernetes}:                                {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
	{gk("argoproj.io", "AnalysisRun"), ProducerRollouts}:               {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
	{gk("autoscaling", "HorizontalPodAutoscaler"), ProducerKEDA}:       {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
	{gk("", "Secret"), ProducerExternalSecrets}:                        {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
	{gk("", "Secret"), ProducerCertManager}:                            {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
	{gk("argoproj.io", "AnalysisRun"), ProducerCellOperator}:           {OriginOperator, ApplyCreateOnly, HealthNotChecked, DeleteByOwner, false},
	{gk("cert-manager.io", "CertificateRequest"), ProducerCertManager}: {OriginDerived, ApplyNone, HealthNotChecked, DeleteByOwner, false},
}

// The matrix holds exactly the expected contracts, each with its apply,
// health, deletion and recreation policy.
func TestObjectContractsMatchTheirPolicies(t *testing.T) {
	got := map[contractKey]bool{}
	for _, c := range objectContracts {
		key := contractKey{gk(c.Group, c.Kind), c.Producer}
		if got[key] {
			t.Errorf("%s from %s has two contracts", key.gk, key.producer)
		}
		got[key] = true
		want, ok := wantContracts[key]
		if !ok {
			t.Errorf("%s from %s has a contract nobody expects", key.gk, key.producer)
			continue
		}
		have := expectedContract{c.Origin, c.Apply, c.Health, c.Deletion, c.RecreateOnImmutableChange}
		if have != want {
			t.Errorf("%s from %s = %+v, want %+v", key.gk, key.producer, have, want)
		}
		if _, ok := KindFor(key.gk); !ok {
			t.Errorf("%s has a contract but no registration", key.gk)
		}
		if c.Origin == OriginDerived && c.Apply != ApplyNone {
			t.Errorf("%s from %s is derived but the operator writes it", key.gk, key.producer)
		}
	}
	for key := range wantContracts {
		if !got[key] {
			t.Errorf("%s from %s has no contract", key.gk, key.producer)
		}
	}
}

// Who owns a field depends on how the app scales and delivers, and the
// operator leaves out of its recurring apply every field it does not own.
func TestFieldOwnershipFollowsModality(t *testing.T) {
	cases := []struct {
		kind       schema.GroupKind
		modalities []Modality
		excluded   []string
	}{
		{gk("apps", "Deployment"), []Modality{ScalingManual, DeliveryDirect}, nil},
		{gk("apps", "Deployment"), []Modality{ScalingAutoscaled, DeliveryDirect}, []string{"spec.replicas"}},
		{gk("apps", "Deployment"), []Modality{ScalingHandoff, DeliveryDirect}, []string{"spec.replicas"}},
		{gk("argoproj.io", "Rollout"), []Modality{ScalingManual, DeliveryCanary}, nil},
		{gk("argoproj.io", "Rollout"), []Modality{ScalingAutoscaled, DeliveryCanary}, []string{"spec.replicas"}},
		{gk("", "Service"), []Modality{ScalingManual, DeliveryDirect}, nil},
		{gk("", "Service"), []Modality{ScalingManual, DeliveryCanary}, []string{"spec.selector"}},
		{gk("traefik.io", "TraefikService"), []Modality{ScalingManual, DeliveryCanary}, []string{"spec.weighted.services"}},
	}
	for _, tc := range cases {
		c, ok := ContractFor(tc.kind, ProducerRenderer)
		if !ok {
			t.Fatalf("%s has no renderer contract", tc.kind)
		}
		if got := c.FieldsExcludedFromApply(tc.modalities...); !slices.Equal(got, tc.excluded) {
			t.Errorf("%s in %v excludes %v, want %v", tc.kind, tc.modalities, got, tc.excluded)
		}
	}

	// The transfer of replicas between the release and an autoscaler goes
	// through the temporary manager (plan B7).
	for _, kind := range []schema.GroupKind{gk("apps", "Deployment"), gk("argoproj.io", "Rollout")} {
		c, _ := ContractFor(kind, ProducerRenderer)
		want := FieldOwnership{Path: "spec.replicas", When: ScalingHandoff, Manager: ManagerScaleHandoff, Write: WriteHandoff}
		if !slices.Contains(c.Fields, want) {
			t.Errorf("%s has no replica handoff through %s: %+v", kind, ManagerScaleHandoff, c.Fields)
		}
		manual := FieldOwnership{Path: "spec.replicas", When: ScalingManual, Manager: ManagerCellOperator, Write: WriteEveryApply}
		if !slices.Contains(c.Fields, manual) {
			t.Errorf("%s does not keep spec.replicas with the operator under manual scaling: %+v", kind, c.Fields)
		}
	}
}

// The fields the API merges as one value (Kubernetes 1.34 Service.spec.selector,
// the Traefik CRD's weighted.services list) are owned whole: no ownership
// entry points inside them, and in each modality one manager writes them.
func TestAtomicFieldsHaveOneOwner(t *testing.T) {
	atomic := map[schema.GroupKind][]string{
		gk("", "Service"):                  {"spec.selector"},
		gk("traefik.io", "TraefikService"): {"spec.weighted.services"},
	}
	modalities := []Modality{ScalingManual, ScalingAutoscaled, ScalingHandoff, DeliveryDirect, DeliveryCanary}
	for _, c := range objectContracts {
		paths := atomic[gk(c.Group, c.Kind)]
		for _, f := range c.Fields {
			for _, p := range paths {
				if strings.HasPrefix(f.Path, p+".") || strings.HasPrefix(f.Path, p+"[") {
					t.Errorf("%s/%s: %s points inside the atomic field %s", c.Kind, c.Producer, f.Path, p)
				}
				if f.Path == p && !f.Atomic {
					t.Errorf("%s/%s: %s is atomic in the API but not in the matrix", c.Kind, c.Producer, p)
				}
			}
		}
		for _, m := range modalities {
			writers := map[string][]string{}
			for _, f := range c.Fields {
				if (f.When == m || f.When == ModalityAlways) && f.Write != WriteNever {
					writers[f.Path] = append(writers[f.Path], f.Manager)
				}
			}
			for path, managers := range writers {
				if len(managers) > 1 {
					t.Errorf("%s/%s in %s: %s has writers %v", c.Kind, c.Producer, m, path, managers)
				}
			}
		}
	}
	for kind, paths := range atomic {
		c, _ := ContractFor(kind, ProducerRenderer)
		for _, p := range paths {
			if !slices.ContainsFunc(c.Fields, func(f FieldOwnership) bool { return f.Path == p }) {
				t.Errorf("%s: the atomic field %s has no owner in the matrix", kind, p)
			}
		}
	}
}

// A health rule never waits on a generation the kind does not report, and
// each scaler is judged on what its own controller exposes (plan B28).
func TestHealthRulesUseWhatTheKindReports(t *testing.T) {
	for _, c := range objectContracts {
		info, _ := KindFor(gk(c.Group, c.Kind))
		if slices.Contains(HealthEvidenceFor(c.Health), EvidenceObservedGeneration) && !info.ReportsObservedGeneration {
			t.Errorf("%s/%s: %s waits on observedGeneration, which %s does not report", c.Kind, c.Producer, c.Health, info.Component)
		}
	}
	want := map[HealthRule][]HealthEvidence{
		HealthScaledObjectReady: {EvidenceReadyCondition, EvidenceNoScalerError, EvidenceAppliedSpecMatches, EvidenceTargetMatchesSpec,
			EvidenceHPAProjectionMatches, EvidenceActivityMatchesSource},
		// keda-add-ons-http 0.16.1 sets the Ready condition with the generation it reconciled
		// (operator/controllers/http/interceptorroute_controller.go), so a Ready of the previous
		// spec does not count.
		HealthInterceptorRouteServing: {EvidenceReadyCondition, EvidenceObservedGeneration, EvidenceAppliedSpecMatches,
			EvidenceInterceptorRoutesHeader, EvidenceFunctionalRequest},
	}
	for rule, evidence := range want {
		if got := HealthEvidenceFor(rule); !slices.Equal(got, evidence) {
			t.Errorf("%s requires %v, want %v", rule, got, evidence)
		}
	}
}

// The producer of an object comes from verified evidence, and an object
// nobody known produced is left alone.
func TestProducerDecidesTheContract(t *testing.T) {
	ptr := func(k schema.GroupKind) *schema.GroupKind { return &k }
	cases := []struct {
		name string
		kind schema.GroupKind
		ev   ProducerEvidence
		want Producer
	}{
		{"rendered HPA", gk("autoscaling", "HorizontalPodAutoscaler"), ProducerEvidence{Rendered: true}, ProducerRenderer},
		{"HPA of a ScaledObject", gk("autoscaling", "HorizontalPodAutoscaler"), ProducerEvidence{Controller: ptr(gk("keda.sh", "ScaledObject"))}, ProducerKEDA},
		{"rendered ScaledObject", gk("keda.sh", "ScaledObject"), ProducerEvidence{Rendered: true}, ProducerRenderer},
		{"ReplicaSet of a Deployment", gk("apps", "ReplicaSet"), ProducerEvidence{Controller: ptr(gk("apps", "Deployment"))}, ProducerKubernetes},
		{"ReplicaSet of a Rollout", gk("apps", "ReplicaSet"), ProducerEvidence{Controller: ptr(gk("argoproj.io", "Rollout"))}, ProducerRollouts},
		{"Secret of an ExternalSecret", gk("", "Secret"), ProducerEvidence{Controller: ptr(gk("external-secrets.io", "ExternalSecret"))}, ProducerExternalSecrets},
		{"TLS Secret of a Certificate", gk("", "Secret"), ProducerEvidence{IssuedForCertificate: true}, ProducerCertManager},
		{"NetworkPolicy of the environment", gk("networking.k8s.io", "NetworkPolicy"), ProducerEvidence{WrittenBy: ProducerEnvironmentController}, ProducerEnvironmentController},
	}
	for _, tc := range cases {
		c, err := ResolveProducer(tc.kind, tc.ev)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if c.Producer != tc.want {
			t.Errorf("%s: producer %s, want %s", tc.name, c.Producer, tc.want)
		}
	}
	refused := []struct {
		name string
		kind schema.GroupKind
		ev   ProducerEvidence
	}{
		{"no evidence", gk("autoscaling", "HorizontalPodAutoscaler"), ProducerEvidence{}},
		{"rendered and controlled", gk("autoscaling", "HorizontalPodAutoscaler"), ProducerEvidence{Rendered: true, Controller: ptr(gk("keda.sh", "ScaledObject"))}},
		{"Secret with an unknown controller", gk("", "Secret"), ProducerEvidence{Controller: ptr(gk("example.com", "Vault"))}},
		{"HPA controlled by a Deployment", gk("autoscaling", "HorizontalPodAutoscaler"), ProducerEvidence{Controller: ptr(gk("apps", "Deployment"))}},
		{"Secret claimed by the renderer", gk("", "Secret"), ProducerEvidence{Rendered: true}},
		// keda-add-ons-http 0.16.1 creates no ScaledObject for an InterceptorRoute: a
		// ScaledObject it controls is not one the operator knows.
		{"ScaledObject of an InterceptorRoute", gk("keda.sh", "ScaledObject"), ProducerEvidence{Controller: ptr(gk("http.keda.sh", "InterceptorRoute"))}},
	}
	for _, tc := range refused {
		if c, err := ResolveProducer(tc.kind, tc.ev); !errors.Is(err, ErrUnknownProducer) {
			t.Errorf("%s: resolved to %s (err %v), want ErrUnknownProducer", tc.name, c.Producer, err)
		}
	}
}

// In one render with canary apps whose names prefix each other, each Rollout
// runs its own app's analysis, and every service selector of every metric of
// that analysis names exactly its own canary Service, by the full Traefik
// identifier <namespace>-<service>-<port>@kubernetescrd.
func TestEachRolloutAnalysesItsOwnCanaryService(t *testing.T) {
	input := renderCombinations()[0].input
	input.ProgressiveDelivery = true
	input.PrometheusAddress = "http://prometheus.monitoring:9090"
	input.Apps = []AppManifestInput{
		{Name: "api", Type: ServiceTypeServer, Port: 8080, ImageRef: "registry.example/api@sha256:aa"},
		{Name: "api-canary", Type: ServiceTypeServer, Port: 8080, ImageRef: "registry.example/c@sha256:bb"},
		{Name: "api-canary-extra", Type: ServiceTypeServer, ImageRef: "registry.example/e@sha256:cc"}, // default port
		{Name: "web", Type: ServiceTypeServer, Port: 3001, ImageRef: "registry.example/web@sha256:dd"},
	}
	docs, err := RenderDocs(input)
	if err != nil {
		t.Fatal(err)
	}
	type object struct {
		Metadata struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec map[string]any `json:"spec"`
	}
	byKind := map[string]map[string]object{}
	for _, d := range docs {
		var o object
		if err := yaml.Unmarshal([]byte(d.YAML), &o); err != nil {
			t.Fatal(err)
		}
		if byKind[d.Kind] == nil {
			byKind[d.Kind] = map[string]object{}
		}
		byKind[d.Kind][d.Name] = o
	}
	traefikID := func(svcName string) string {
		svc, ok := byKind["Service"][svcName]
		if !ok {
			t.Fatalf("Service %q was not rendered", svcName)
		}
		port := svc.Spec["ports"].([]any)[0].(map[string]any)["port"]
		return fmt.Sprintf("%s-%s-%v@kubernetescrd", svc.Metadata.Namespace, svcName, port)
	}
	if len(byKind["Rollout"]) != len(input.Apps) {
		t.Fatalf("rendered %d Rollouts, want %d", len(byKind["Rollout"]), len(input.Apps))
	}
	selector := regexp.MustCompile(`service\s*(=~|!~|!=|=)\s*"([^"]*)"`)
	for name, ro := range byKind["Rollout"] {
		canary := ro.Spec["strategy"].(map[string]any)["canary"].(map[string]any)
		want := traefikID(canary["canaryService"].(string))
		var templates []string
		for _, step := range canary["steps"].([]any) {
			if a, ok := step.(map[string]any)["analysis"]; ok {
				for _, tpl := range a.(map[string]any)["templates"].([]any) {
					templates = append(templates, tpl.(map[string]any)["templateName"].(string))
				}
			}
		}
		if len(templates) == 0 {
			t.Fatalf("Rollout %s runs no analysis", name)
		}
		app := ro.Metadata.Labels["app"]
		for _, tplName := range templates {
			tpl, ok := byKind["AnalysisTemplate"][tplName]
			if !ok {
				t.Fatalf("Rollout %s names AnalysisTemplate %q, which was not rendered", name, tplName)
			}
			if tpl.Metadata.Labels["app"] != app {
				t.Errorf("Rollout %s (app %s) runs the analysis of app %s", name, app, tpl.Metadata.Labels["app"])
			}
			for _, m := range tpl.Spec["metrics"].([]any) {
				metric := m.(map[string]any)
				query := metric["provider"].(map[string]any)["prometheus"].(map[string]any)["query"].(string)
				found := selector.FindAllStringSubmatch(query, -1)
				if len(found) < 2 {
					t.Errorf("%s/%s: the success ratio needs a service selector in both operands: %s", tplName, metric["name"], query)
				}
				for _, sel := range found {
					if sel[1] != "=" || sel[2] != want {
						t.Errorf("%s/%s: selector service%s%q, want service=%q", tplName, metric["name"], sel[1], sel[2], want)
					}
				}
			}
		}
	}
}
