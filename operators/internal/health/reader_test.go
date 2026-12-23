// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package health_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/health"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const fieldOwner = "loop-cell-operator"

var (
	scheme = runtime.NewScheme()
	admin  client.WithWatch
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return 0, errors.New("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		return 0, fmt.Errorf("start envtest: %w", err)
	}
	defer func() { _ = env.Stop() }()
	if admin, err = client.NewWithWatch(cfg, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	return m.Run(), nil
}

// applied is the Deployment the operator applies: in an autoscaled modality it leaves the
// replica count out, so the autoscaler owns it.
func applied(ns, image string, replicas *int64) *unstructured.Unstructured {
	spec := map[string]any{
		"selector": map[string]any{"matchLabels": map[string]any{"app": "web"}},
		"template": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"app": "web"}},
			"spec":     map[string]any{"containers": []any{map[string]any{"name": "web", "image": image}}},
		},
	}
	if replicas != nil {
		spec["replicas"] = *replicas
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"namespace": ns, "name": "web"},
		"spec":     spec,
	}}
}

func namespace(t *testing.T, name string) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: name + "-"}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	return ns.Name
}

func apply(t *testing.T, u *unstructured.Unstructured) {
	t.Helper()
	if err := admin.Apply(context.Background(), client.ApplyConfigurationFromUnstructured(u.DeepCopy()), client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
}

func scale(t *testing.T, c client.Client, ns string, replicas int32) {
	t.Helper()
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"}}
	s := &autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: replicas}}
	if err := c.SubResource("scale").Update(context.Background(), dep, client.WithSubResourceBody(s), client.FieldOwner("keda")); err != nil {
		t.Fatal(err)
	}
}

// The template evidence is the API server's own answer: a dry run of the operator's apply.
// A scale written by the autoscaler, which the operator does not apply, leaves it; a template
// another writer changed, or a field another manager took, does not.
func TestReaderAsksTheAPIServerWhetherTheTemplateIsTheApplied(t *testing.T) {
	ctx := context.Background()
	ns := namespace(t, "template")
	want := applied(ns, "registry.example/web@sha256:aaaa", nil)
	apply(t, want)
	r := health.Reader{Client: admin, FieldOwner: fieldOwner}
	target := health.Target{Namespace: ns, Deployment: "web", Applied: want}
	obs, err := r.Read(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if obs.Deployment == nil || !obs.Evidence.TemplateApplied || !obs.Stable {
		t.Fatalf("the Deployment as applied: %+v", obs.Evidence)
	}
	scale(t, admin, ns, 5)
	if obs, err = r.Read(ctx, target); err != nil || !obs.Evidence.TemplateApplied {
		t.Fatalf("a scale the operator does not apply was taken for drift: %v, %+v", err, obs.Evidence)
	}
	dep := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, dep); err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers[0].Image = "registry.example/web@sha256:bbbb"
	if err := admin.Update(ctx, dep, client.FieldOwner("someone-else")); err != nil {
		t.Fatal(err)
	}
	if obs, err = r.Read(ctx, target); err != nil || obs.Evidence.TemplateApplied {
		t.Fatalf("a template another writer changed was taken for the applied one: %v, %+v", err, obs.Evidence)
	}
	// An apply under the operator's own field manager takes no field from it, so no conflict
	// answers; the dry run would put the template back, and the generation it answers shows it.
	ns3 := namespace(t, "same-manager")
	same := applied(ns3, "registry.example/web@sha256:aaaa", nil)
	apply(t, same)
	apply(t, applied(ns3, "registry.example/web@sha256:cccc", nil))
	if obs, err = r.Read(ctx, health.Target{Namespace: ns3, Deployment: "web", Applied: same}); err != nil || obs.Evidence.TemplateApplied {
		t.Fatalf("a template applied again under the operator's own field manager was taken for the applied one: %v, %+v", err, obs.Evidence)
	}
	// Nothing of the dry run was stored.
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, dep); err != nil || dep.Spec.Template.Spec.Containers[0].Image != "registry.example/web@sha256:bbbb" {
		t.Fatalf("the dry run changed the Deployment: %v, %s", err, dep.Spec.Template.Spec.Containers[0].Image)
	}
	// The operator applies a replica count: an autoscaler's write over it is drift.
	ns2 := namespace(t, "manual")
	manual := applied(ns2, "registry.example/web@sha256:aaaa", ptr64(2))
	apply(t, manual)
	scale(t, admin, ns2, 4)
	if obs, err = r.Read(ctx, health.Target{Namespace: ns2, Deployment: "web", Applied: manual}); err != nil || obs.Evidence.TemplateApplied {
		t.Fatalf("a replica count the operator applies, written over, was taken for the applied one: %v, %+v", err, obs.Evidence)
	}
}

func ptr64(v int64) *int64 { return &v }

// A scale written between the first and the last read of the Deployment makes the
// observation unstable, and Evaluate decides nothing on it.
func TestReaderMarksAnObservationTheScaleMovedUnder(t *testing.T) {
	ctx := context.Background()
	ns := namespace(t, "moved")
	want := applied(ns, "registry.example/web@sha256:aaaa", nil)
	apply(t, want)
	moved := false
	c := interceptor.NewClient(admin, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok && !moved {
				moved = true
				scale(t, c, ns, 3)
			}
			return c.List(ctx, list, opts...)
		},
	})
	obs, err := health.Reader{Client: c, FieldOwner: fieldOwner}.Read(ctx, health.Target{Namespace: ns, Deployment: "web", Applied: want})
	if err != nil {
		t.Fatal(err)
	}
	if obs.Stable {
		t.Fatal("an observation the scale moved under was taken as one state")
	}
	got := health.Evaluate(health.Expectation{Role: health.RoleWorkerReplicas, Revision: 1, DeploymentUID: obs.Deployment.UID}, obs)
	if got.Status != health.StatusUnknown || got.Reason != health.ReasonChangedDuringReading {
		t.Fatalf("got %s/%s, want Unknown/%s", got.Status, got.Reason, health.ReasonChangedDuringReading)
	}
}

// A Deployment that is not there is observed as absent, not as an error.
func TestReaderObservesAMissingDeployment(t *testing.T) {
	ns := namespace(t, "missing")
	obs, err := health.Reader{Client: admin, FieldOwner: fieldOwner}.Read(context.Background(), health.Target{Namespace: ns, Deployment: "web", Applied: applied(ns, "x", nil)})
	if err != nil || obs.Deployment != nil {
		t.Fatalf("got %v, %+v", err, obs.Deployment)
	}
}
