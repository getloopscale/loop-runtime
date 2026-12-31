// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// fixedServer is a server of two replicas with no autoscaling.
func fixedServer(name string) AppManifestInput {
	return AppManifestInput{
		Name: name, Type: ServiceTypeServer, Port: 8080, Replicas: 2,
		ImageRef:      "reg:5000/acme/webapp" + fixtureDigest,
		CustomDomains: []CustomDomainInput{{Domain: name + ".example.org", ID: "d-" + name}},
	}
}

func scaledObjectsOf(t *testing.T, rendered string) map[string]kedaScaledObject {
	t.Helper()
	out := map[string]kedaScaledObject{}
	for _, doc := range docsOfKind(t, rendered, "ScaledObject") {
		var so kedaScaledObject
		if err := sigsyaml.Unmarshal([]byte(doc), &so); err != nil {
			t.Fatalf("parse ScaledObject: %v", err)
		}
		out[so.Metadata.Name] = so
	}
	return out
}

func deploymentsOf(t *testing.T, rendered string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, doc := range docsOfKind(t, rendered, "Deployment") {
		var d map[string]any
		if err := sigsyaml.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatalf("parse Deployment: %v", err)
		}
		out[d["metadata"].(map[string]any)["name"].(string)] = d
	}
	return out
}

func ingressRoutesOf(t *testing.T, rendered string) []traefikIngressRoute {
	t.Helper()
	var out []traefikIngressRoute
	for _, doc := range docsOfKind(t, rendered, "IngressRoute") {
		var r traefikIngressRoute
		if err := sigsyaml.Unmarshal([]byte(doc), &r); err != nil {
			t.Fatalf("parse IngressRoute: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// With the permanent scale chain every app, of fixed replicas too, is scaled by its canonical
// ScaledObject: a fixed app's has its replicas as both bounds, and the Deployment the
// ScaledObject scales carries no replicas of its own. A scale, a pause and a resume then only
// change an object the confirmed revision already holds.
func TestThePermanentScaleChainScalesAFixedAppByItsCanonicalScaledObject(t *testing.T) {
	input := baseInput()
	input.PermanentScaleChain = true
	worker := AppManifestInput{Name: "jobs", Type: ServiceTypeWorker, Replicas: 3, ImageRef: "reg:5000/acme/jobs" + fixtureDigest}
	input.Apps = []AppManifestInput{fixedServer("api"), worker}
	rendered := mustRender(t, input)

	scaled := scaledObjectsOf(t, rendered)
	deployments := deploymentsOf(t, rendered)
	for _, app := range []struct {
		name     string
		replicas int
	}{{"api", 2}, {"jobs", 3}} {
		so, ok := scaled[ScaledObjectName(input.ProjectID, app.name)]
		if !ok {
			t.Fatalf("no canonical ScaledObject for the fixed app %s; rendered %v", app.name, slices.Collect(mapKeys(scaled)))
		}
		if so.Spec.MinReplicaCount != app.replicas || so.Spec.MaxReplicaCount != app.replicas {
			t.Errorf("%s: bounds %d..%d, want %d..%d", app.name, so.Spec.MinReplicaCount, so.Spec.MaxReplicaCount, app.replicas, app.replicas)
		}
		if so.Spec.ScaleTargetRef.Name != WorkloadName(input.ProjectID, app.name) || so.Spec.CooldownPeriod != 0 {
			t.Errorf("%s: ScaledObject %+v, want it to target the Deployment with no cooldown", app.name, so.Spec)
		}
		if len(so.Spec.Triggers) != 1 || so.Spec.Triggers[0].Type != "cpu" {
			t.Errorf("%s: triggers %+v, want the one CPU trigger", app.name, so.Spec.Triggers)
		}
		if _, ok := so.Metadata.Annotations[cellapi.PausedReplicasAnnotation]; ok {
			t.Errorf("%s: a render that is not paused carries %s", app.name, cellapi.PausedReplicasAnnotation)
		}
		spec := deployments[WorkloadName(input.ProjectID, app.name)]["spec"].(map[string]any)
		if r, ok := spec["replicas"]; ok {
			t.Errorf("%s: the Deployment carries replicas %v beside its ScaledObject", app.name, r)
		}
	}

	// Without it, the render of a GitOps cell is the one it always was.
	input.PermanentScaleChain = false
	rendered = mustRender(t, input)
	if got := scaledObjectsOf(t, rendered); len(got) != 0 {
		t.Errorf("the GitOps render gave fixed apps ScaledObjects %v", slices.Collect(mapKeys(got)))
	}
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func scaleToZeroServerNamed(name string) AppManifestInput {
	app := scaleToZeroServer()
	app.Name = name
	return app
}

// A paused render holds every workload at zero through its canonical ScaledObject and sends
// every route of every server, its default host and its custom domains, to the paused Service,
// ahead of the interceptor of an app at zero.
func TestAPausedRenderHoldsEveryAppAtZeroBehindThePausedService(t *testing.T) {
	input := baseInput()
	input.PermanentScaleChain = true
	input.Paused = true
	zero := scaleToZeroServerNamed("web")
	zero.CustomDomains = []CustomDomainInput{{Domain: "web.example.org", ID: "d-web"}}
	hpa := fixedServer("shop")
	hpa.Autoscaling = &AutoscalingConfig{MinReplicas: 2, MaxReplicas: 5, TargetCPU: 70}
	input.Apps = []AppManifestInput{fixedServer("api"), zero, hpa,
		{Name: "jobs", Type: ServiceTypeWorker, Replicas: 1, ImageRef: "reg:5000/acme/jobs" + fixtureDigest}}
	rendered := mustRender(t, input)

	scaled := scaledObjectsOf(t, rendered)
	for _, app := range input.Apps {
		so, ok := scaled[ScaledObjectName(input.ProjectID, app.Name)]
		if !ok {
			t.Fatalf("no canonical ScaledObject for the paused app %s", app.Name)
		}
		if got := so.Metadata.Annotations[cellapi.PausedReplicasAnnotation]; got != cellapi.PausedReplicas {
			t.Errorf("%s: %s is %q, want %q", app.Name, cellapi.PausedReplicasAnnotation, got, cellapi.PausedReplicas)
		}
	}
	routes := ingressRoutesOf(t, rendered)
	if len(routes) != 6 {
		t.Fatalf("rendered %d IngressRoutes, want 6: three default hosts and three custom domains", len(routes))
	}
	want := []traefikRouteService{{Name: cellapi.PausedServiceName, Port: cellapi.PausedServicePort}}
	for _, r := range routes {
		for _, rule := range r.Spec.Routes {
			if !reflect.DeepEqual(rule.Services, want) {
				t.Errorf("route %s leads to %+v, want the paused Service %+v", r.Metadata.Name, rule.Services, want)
			}
		}
	}
}

// snapshotRootFields are what a test reads of a snapshot's root beyond decodedSnapshot.
type snapshotRootFields struct {
	Name         string `json:"name"`
	Unit         string `json:"unit"`
	Content      string `json:"content"`
	MinReplicas  *int64 `json:"minReplicas"`
	Delivery     string `json:"delivery"`
	DirectReason string `json:"directReason"`
}

func snapshotRoots(t *testing.T, raw []byte) map[string]snapshotRootFields {
	t.Helper()
	var s struct {
		Roots []snapshotRootFields `json:"roots"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode the snapshot: %v", err)
	}
	out := map[string]snapshotRootFields{}
	for _, r := range s.Roots {
		out[r.Name] = r
	}
	return out
}

func snapshotScaledObjects(t *testing.T, raw []byte) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, o := range decodeSnapshot(t, raw).Objects {
		if o.Manifest["kind"] == "ScaledObject" {
			out[o.Manifest["metadata"].(map[string]any)["name"].(string)] = o.Manifest
		}
	}
	return out
}

// The pause changes nothing of a workload but its paused replicas: the ScaledObject keeps its
// bounds, the workload its content and its floor, which the cell classifies the workload's role
// by (a floor of zero would be an app at zero, not a paused one). The workload says it is
// delivered directly because it is paused, and a progressive server runs no canary while
// paused, whose weighted route would lead around the paused Service.
func TestThePauseKeepsEveryWorkloadsBoundsFloorAndContent(t *testing.T) {
	in := snapshotInputs()["canary-mixed"]
	running := mustSnapshot(t, in)
	in.Paused = true
	paused := mustSnapshot(t, in)

	before, after := snapshotRoots(t, running), snapshotRoots(t, paused)
	for name, r := range before {
		if r.Unit == snapshotUnitCanary {
			if _, ok := after[name]; ok {
				t.Errorf("the paused snapshot holds the canary unit %s", name)
			}
			continue
		}
		got, ok := after[name]
		if !ok {
			t.Fatalf("the paused snapshot lost the root %s", name)
		}
		if r.Unit != snapshotUnitWorkload {
			continue
		}
		if r.MinReplicas == nil || got.MinReplicas == nil || *got.MinReplicas != *r.MinReplicas {
			t.Errorf("%s: floor %v paused, %v running; the pause must keep it", name, deref(got.MinReplicas), deref(r.MinReplicas))
		}
		if got.Content != r.Content {
			t.Errorf("%s: the pause changed the workload's content", name)
		}
		if got.Delivery != snapshotDeliveryDirect || got.DirectReason != snapshotDirectPaused {
			t.Errorf("%s: delivery %s (%s) paused, want direct because paused", name, got.Delivery, got.DirectReason)
		}
	}
	stable := 0
	for _, o := range decodeSnapshot(t, paused).Objects {
		if o.Manifest["kind"] != "IngressRoute" {
			continue
		}
		stable++
		spec, _ := o.Manifest["spec"].(map[string]any)
		for _, r := range spec["routes"].([]any) {
			services := r.(map[string]any)["services"].([]any)
			svc, _ := services[0].(map[string]any)
			if len(services) != 1 || svc["name"] != cellapi.PausedServiceName || fmt.Sprint(svc["port"]) != fmt.Sprint(cellapi.PausedServicePort) {
				t.Errorf("the paused snapshot's route %v leads to %v, want the paused Service", o.Manifest["metadata"], services)
			}
		}
	}
	if stable == 0 {
		t.Fatal("the paused snapshot holds no route")
	}
	soBefore, soAfter := snapshotScaledObjects(t, running), snapshotScaledObjects(t, paused)
	if len(soAfter) != len(in.Apps) {
		t.Fatalf("the paused snapshot holds %d ScaledObjects for %d apps", len(soAfter), len(in.Apps))
	}
	for name, so := range soBefore {
		got := soAfter[name]
		if !reflect.DeepEqual(got["spec"], so["spec"]) {
			t.Errorf("%s: the pause changed the ScaledObject's spec:\n%v\n%v", name, so["spec"], got["spec"])
		}
		annotations, _ := got["metadata"].(map[string]any)["annotations"].(map[string]any)
		if annotations[cellapi.PausedReplicasAnnotation] != cellapi.PausedReplicas {
			t.Errorf("%s: annotations %v, want %s %q", name, annotations, cellapi.PausedReplicasAnnotation, cellapi.PausedReplicas)
		}
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// The interceptor's and the paused Services are the cell's, which keeps both in every namespace
// it delivers to under the exact names its admission admits: the snapshot holds neither, paused
// or not, and its routes name them.
func TestTheSnapshotHoldsNoServiceTheCellKeeps(t *testing.T) {
	for _, name := range []string{"direct-scale-to-zero", "canary-mixed", "direct-manual"} {
		in := snapshotInputs()[name]
		for _, paused := range []bool{false, true} {
			in.Paused = paused
			for _, o := range decodeSnapshot(t, mustSnapshot(t, in)).Objects {
				meta, _ := o.Manifest["metadata"].(map[string]any)
				if n := meta["name"]; o.Manifest["kind"] == "Service" && (n == cellapi.PausedServiceName || n == InterceptorService) {
					t.Errorf("%s (paused %v): the snapshot holds the Service %s under %s", name, paused, n, o.Root)
				}
			}
		}
	}
}
