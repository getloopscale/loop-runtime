// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package health_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const fieldOwner = "loop-cell-operator"

var testRelease = health.Release{Environment: "env-a", Epoch: 1, Revision: 1}

var (
	scheme = runtime.NewScheme()
	// admin is the API server's client, set by the first test that asks for the server.
	admin   client.WithWatch
	started sync.Once
	env     *envtest.Environment
	startup error
)

// TestMain stops the API server if a test started it. Only the Reader tests start one, so
// the tests of Evaluate, and each mutant run on them alone, start no API server.
func TestMain(m *testing.M) {
	code := m.Run()
	if env != nil {
		if err := env.Stop(); err != nil {
			fmt.Fprintln(os.Stderr, "stop envtest:", err)
			code = 2
		}
	}
	os.Exit(code)
}

// apiServer starts the API server once for the tests that read from one.
func apiServer(t *testing.T) {
	t.Helper()
	started.Do(func() {
		if os.Getenv("KUBEBUILDER_ASSETS") == "" {
			startup = errors.New("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
			return
		}
		if startup = clientgoscheme.AddToScheme(scheme); startup != nil {
			return
		}
		env = &envtest.Environment{}
		cfg, err := envtestguard.Start(env)
		if err != nil {
			env, startup = nil, fmt.Errorf("start envtest: %w", err)
			return
		}
		admin, startup = client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	})
	if startup != nil {
		t.Fatal(startup)
	}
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
	apiServer(t)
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
	want := applied(ns, "registry.example/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil)
	apply(t, want)
	r := health.Reader{Client: admin, FieldOwner: fieldOwner}
	target := health.Target{Namespace: ns, Deployment: "web", Release: testRelease, Applied: want}
	obs, err := r.Read(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if obs.Deployment == nil || obs.Evidence.TemplateApplied != testRelease || !obs.Stable {
		t.Fatalf("the Deployment as applied: %+v", obs.Evidence)
	}
	scale(t, admin, ns, 5)
	if obs, err = r.Read(ctx, target); err != nil || obs.Evidence.TemplateApplied != testRelease {
		t.Fatalf("a scale the operator does not apply was taken for drift: %v, %+v", err, obs.Evidence)
	}
	dep := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, dep); err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers[0].Image = "registry.example/web@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err := admin.Update(ctx, dep, client.FieldOwner("someone-else")); err != nil {
		t.Fatal(err)
	}
	if obs, err = r.Read(ctx, target); err != nil || obs.Evidence.TemplateApplied != (health.Release{}) {
		t.Fatalf("a template another writer changed was taken for the applied one: %v, %+v", err, obs.Evidence)
	}
	// An apply under the operator's own field manager takes no field from it, so no conflict
	// answers; the dry run would put the template back, and the generation it answers shows it.
	ns3 := namespace(t, "same-manager")
	same := applied(ns3, "registry.example/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil)
	apply(t, same)
	apply(t, applied(ns3, "registry.example/web@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", nil))
	if obs, err = r.Read(ctx, health.Target{Namespace: ns3, Deployment: "web", Release: testRelease, Applied: same}); err != nil || obs.Evidence.TemplateApplied != (health.Release{}) {
		t.Fatalf("a template applied again under the operator's own field manager was taken for the applied one: %v, %+v", err, obs.Evidence)
	}
	// Nothing of the dry run was stored, where it went through without a conflict.
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns3, Name: "web"}, dep); err != nil || dep.Spec.Template.Spec.Containers[0].Image != "registry.example/web@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" {
		t.Fatalf("the dry run changed the Deployment: %v, %s", err, dep.Spec.Template.Spec.Containers[0].Image)
	}
	// The operator applies a replica count: an autoscaler's write over it is drift.
	ns2 := namespace(t, "manual")
	manual := applied(ns2, "registry.example/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ptr64(2))
	apply(t, manual)
	scale(t, admin, ns2, 4)
	if obs, err = r.Read(ctx, health.Target{Namespace: ns2, Deployment: "web", Release: testRelease, Applied: manual}); err != nil || obs.Evidence.TemplateApplied != (health.Release{}) {
		t.Fatalf("a replica count the operator applies, written over, was taken for the applied one: %v, %+v", err, obs.Evidence)
	}
}

func ptr64(v int64) *int64 { return &v }

// A scale written between the two reads of the Deployment makes the observation unstable,
// and Evaluate decides nothing on it.
func TestReaderMarksAnObservationTheScaleMovedUnder(t *testing.T) {
	ctx := context.Background()
	ns := namespace(t, "moved")
	want := applied(ns, "registry.example/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil)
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
	obs, err := health.Reader{Client: c, FieldOwner: fieldOwner}.Read(ctx, health.Target{Namespace: ns, Deployment: "web", Release: testRelease, Applied: want})
	if err != nil {
		t.Fatal(err)
	}
	if obs.Stable {
		t.Fatal("an observation the scale moved under was taken as one state")
	}
	got := health.Evaluate(health.Expectation{Component: "web", Role: health.RoleWorkerReplicas, Release: testRelease, MinReplicas: 1, DeploymentUID: obs.Deployment.UID}, obs)
	if got.Status != health.StatusUnknown || got.Reason != health.ReasonChangedDuringReading {
		t.Fatalf("got %s/%s, want Unknown/%s", got.Status, got.Reason, health.ReasonChangedDuringReading)
	}
}

// A Deployment that is not there is observed as absent, not as an error.
func TestReaderObservesAMissingDeployment(t *testing.T) {
	ns := namespace(t, "missing")
	obs, err := health.Reader{Client: admin, FieldOwner: fieldOwner}.Read(context.Background(), health.Target{Namespace: ns, Deployment: "web", Release: testRelease, Applied: applied(ns, "x", nil)})
	if err != nil || obs.Deployment != nil {
		t.Fatalf("got %v, %+v", err, obs.Deployment)
	}
}

// server creates a server's objects as the cell would have them: the operator's Deployment
// and Service, one pod and the EndpointSlice that routes to it.
func server(t *testing.T, c client.Client, ns string) *unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	want := applied(ns, "registry.example/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil)
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(want.DeepCopy()), client.FieldOwner(fieldOwner), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"}, Ports: []corev1.ServicePort{{Name: "http", Port: 80}}}}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-a", Labels: map[string]string{"app": "web"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "registry.example/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}}
	for _, o := range []client.Object{svc, p} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	es := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-x", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: p.Name, UID: p.UID}}}}
	if err := c.Create(ctx, es); err != nil {
		t.Fatal(err)
	}
	return want
}

// The Deployment staying at one version is not enough: a pod, a Service or an EndpointSlice
// written, created or deleted between the two reads makes the observation unstable too.
func TestReaderMarksAnObservationAnyObjectMovedUnder(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, ns string)
	}{
		{"a pod written", func(t *testing.T, ns string) {
			p := &corev1.Pod{}
			if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web-a"}, p); err != nil {
				t.Fatal(err)
			}
			p.Annotations = map[string]string{"example.com/touched": "true"}
			if err := admin.Update(ctx, p); err != nil {
				t.Fatal(err)
			}
		}},
		{"an EndpointSlice created", func(t *testing.T, ns string) {
			es := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-y", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}},
				AddressType: discoveryv1.AddressTypeIPv4}
			if err := admin.Create(ctx, es); err != nil {
				t.Fatal(err)
			}
		}},
		{"a ReplicaSet of the Deployment created", func(t *testing.T, ns string) {
			dep := &appsv1.Deployment{}
			if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, dep); err != nil {
				t.Fatal(err)
			}
			rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-h9",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
				Spec: appsv1.ReplicaSetSpec{Selector: dep.Spec.Selector, Template: dep.Spec.Template}}
			if err := admin.Create(ctx, rs); err != nil {
				t.Fatal(err)
			}
		}},
		{"the Service written", func(t *testing.T, ns string) {
			svc := &corev1.Service{}
			if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, svc); err != nil {
				t.Fatal(err)
			}
			svc.Labels = map[string]string{"example.com/touched": "true"}
			if err := admin.Update(ctx, svc); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := namespace(t, "children")
			want := server(t, admin, ns)
			written := false
			c := interceptor.NewClient(admin, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if err := c.List(ctx, list, opts...); err != nil {
						return err
					}
					if _, ok := list.(*discoveryv1.EndpointSliceList); ok && !written {
						written = true
						tc.write(t, ns)
					}
					return nil
				},
			})
			obs, err := health.Reader{Client: c, FieldOwner: fieldOwner}.Read(ctx, health.Target{Namespace: ns, Deployment: "web", Service: "web", Release: testRelease, Applied: want})
			if err != nil {
				t.Fatal(err)
			}
			if !written || obs.Stable {
				t.Fatalf("an observation with %s between its reads was taken as one state", tc.name)
			}
		})
	}
	ns := namespace(t, "still")
	want := server(t, admin, ns)
	obs, err := health.Reader{Client: admin, FieldOwner: fieldOwner}.Read(ctx, health.Target{Namespace: ns, Deployment: "web", Service: "web", Release: testRelease, Applied: want})
	if err != nil || !obs.Stable || obs.Service == nil || len(obs.EndpointSlices) != 1 || len(obs.Pods) != 1 {
		t.Fatalf("an observation with nothing written between its reads: %v, stable %v, %d slices, %d pods", err, obs.Stable, len(obs.EndpointSlices), len(obs.Pods))
	}
}

// The objects of another component of the namespace are not this one's: a neighbour that
// changes all the time does not keep this component from ever being observed.
func TestReaderObservesAComponentWhileItsNeighbourChanges(t *testing.T) {
	ctx := context.Background()
	ns := namespace(t, "neighbour")
	want := server(t, admin, ns)
	other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cron-a", Labels: map[string]string{"app": "cron"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "cron", Image: "registry.example/cron@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}}}
	if err := admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	written := false
	c := interceptor.NewClient(admin, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if _, ok := list.(*discoveryv1.EndpointSliceList); ok && !written {
				written = true
				p := &corev1.Pod{}
				if err := admin.Get(ctx, client.ObjectKeyFromObject(other), p); err != nil {
					t.Fatal(err)
				}
				p.Annotations = map[string]string{"example.com/touched": "true"}
				if err := admin.Update(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			return nil
		},
	})
	obs, err := health.Reader{Client: c, FieldOwner: fieldOwner}.Read(ctx, health.Target{Namespace: ns, Deployment: "web", Service: "web", Release: testRelease, Applied: want})
	if err != nil || !written || !obs.Stable {
		t.Fatalf("a pod of another component written between the reads made the observation unstable: %v, written %v, stable %v", err, written, obs.Stable)
	}
}
