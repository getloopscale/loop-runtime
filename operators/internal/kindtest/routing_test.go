// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

const (
	routerNamespace = "traefik"
	routerSelector  = "app.kubernetes.io/name=traefik"
	// routerAPIPort is the loopback entry point where infra/helm/traefik/values.yaml serves
	// the API.
	routerAPIPort = "9001"
)

var (
	services = schema.GroupVersionResource{Version: "v1", Resource: "services"}
)

// gate holds what passes through it while it is shut.
type gate struct {
	mu   sync.Mutex
	open chan struct{}
}

func newGate() *gate {
	g := &gate{open: make(chan struct{})}
	close(g.open)
	return g
}

func (g *gate) shut() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.open:
		g.open = make(chan struct{})
	default:
	}
}

func (g *gate) reopen() {
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-g.open:
	default:
		close(g.open)
	}
}

func (g *gate) wait() {
	g.mu.Lock()
	open := g.open
	g.mu.Unlock()
	<-open
}

// gatedBody hands on what it read only while the gate is open: an event of a watch that
// arrives while the gate is shut reaches the reader once it opens again.
type gatedBody struct {
	io.ReadCloser
	g *gate
}

func (b gatedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.g.wait()
	return n, err
}

// apiProxy serves the cell's API server on the kind network, for one router replica's
// provider, and shuts that replica's view of the cluster when the test asks: its lists and
// watches stop where they are, as a provider that lags would. The replica's own token passes
// through, so it reads as the router's ServiceAccount.
func apiProxy(t *testing.T) (endpoint string, g *gate) {
	t.Helper()
	ip, err := kindGateway()
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(adminCfg.Host)
	if err != nil {
		t.Fatal(err)
	}
	transport, err := rest.TransportFor(&rest.Config{Host: adminCfg.Host, TLSClientConfig: rest.TLSClientConfig{
		CAData: adminCfg.CAData, CAFile: adminCfg.CAFile, ServerName: adminCfg.ServerName,
	}})
	if err != nil {
		t.Fatal(err)
	}
	g = newGate()
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = target.Host
		},
		Transport:     transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			resp.Body = gatedBody{ReadCloser: resp.Body, g: g}
			return nil
		},
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.wait()
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		g.reopen()
		_ = srv.Close()
	})
	return "http://" + ln.Addr().String(), g
}

// heldRouter starts a third router replica, the cell's own pod template with its Kubernetes
// CRD provider reading through endpoint, and waits until it serves.
func heldRouter(t *testing.T, kube kubernetes.Interface, endpoint string) *corev1.Pod {
	t.Helper()
	ctx := context.Background()
	d := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: routerNamespace, Name: "traefik"}, d); err != nil {
		t.Fatalf("the cell's Traefik Deployment: %v", err)
	}
	pod := &corev1.Pod{
		// A generated name: two tests that each hold a replica never collide on one still
		// terminating.
		ObjectMeta: metav1.ObjectMeta{Namespace: routerNamespace, GenerateName: "traefik-held-" + runID + "-", Labels: d.Spec.Template.Labels},
		Spec:       *d.Spec.Template.Spec.DeepCopy(),
	}
	// The test never reads how a replica shuts down: it goes at once, and the next test does
	// not wait for its graceful shutdown.
	pod.Spec.TerminationGracePeriodSeconds = ptr.To[int64](1)
	c := &pod.Spec.Containers[0]
	c.Args = append(c.Args, "--providers.kubernetescrd.endpoint="+endpoint)
	// A replica an earlier test left, still terminating, would answer the operator's reads
	// in this test's place.
	if err := routersSettle(kube); err != nil {
		t.Fatalf("before the held router: %v", err)
	}
	if err := admin.Create(ctx, pod); err != nil {
		t.Fatalf("the held router: %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Delete(context.Background(), pod); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete the held router %s: %v", pod.Name, err)
			return
		}
		if err := routersSettle(kube); err != nil {
			t.Errorf("after the held router %s: %v", pod.Name, err)
		}
	})
	deadline := time.Now().Add(3 * time.Minute)
	for {
		p, err := kube.CoreV1().Pods(routerNamespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, cond := range p.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				return p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the held router %s is not ready after three minutes: %+v", pod.Name, p.Status)
		}
		time.Sleep(time.Second)
	}
}

// routersSettle waits until no router pod is terminating. A terminating replica stops serving
// its API before it goes, and the operator reads every router pod that has an address,
// terminating or not (routes.Routers.Drained): it refuses every retirement while one is there.
func routersSettle(kube kubernetes.Interface) error {
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		list, err := kube.CoreV1().Pods(routerNamespace).List(ctx, metav1.ListOptions{LabelSelector: routerSelector})
		if err != nil {
			return fmt.Errorf("list the router pods: %w", err)
		}
		var terminating []string
		for _, p := range list.Items {
			if p.DeletionTimestamp != nil {
				terminating = append(terminating, p.Name)
			}
		}
		if len(terminating) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("router pods %v are still terminating after two minutes", terminating)
		}
		time.Sleep(time.Second)
	}
}

// backend starts a pod behind a Service of the root's name, so that the routers install the
// Service (a Service without endpoints is not installed), and returns the Service. The pod runs
// the backend app behind the in-flight sidecar, whose named port the Service targets.
func backend(t *testing.T, w *barrier.Writer, ns, name string) *unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{"backend": name}},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{mustSidecar(t, pinnedImage(t, "mirror.gcr.io/envoyproxy/envoy"), 8080, 8081)},
			Containers: []corev1.Container{{
				Name: "app", Image: backendImage(t), ImagePullPolicy: corev1.PullNever,
				Args: []string{"-listen=127.0.0.1:8081"},
			}},
		},
	}
	if err := admin.Create(ctx, pod); err != nil {
		t.Fatalf("backend pod %s: %v", name, err)
	}
	svc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{
			"selector": map[string]any{"backend": name},
			"ports":    []any{map[string]any{"name": "http", "port": int64(80), "targetPort": "http"}},
		},
	}}
	if _, err := w.Create(ctx, svc); err != nil {
		t.Fatalf("Service %s: %v", name, err)
	}
	return svc
}

// ingressRoute routes host-<run ID>.example to the Service named backend.
func ingressRoute(ns, name, host, backend string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
			"match": "Host(`" + host + "-" + runID + ".example`)", "kind": "Rule",
			"services": []any{map[string]any{"name": backend, "port": int64(80)}},
		}}},
	}}
}

// installs tells whether a router pod built a service from Service ns/name.
func installs(ctx context.Context, r routes.Routers, pod corev1.Pod, ns, name string) (bool, error) {
	raw, err := r.Rawdata(ctx, pod)
	if err != nil {
		return false, err
	}
	var rc struct {
		Services map[string]struct {
			Metadata struct {
				Kubernetes struct {
					Sources []struct{ Kind, Namespace, Name string } `json:"sources"`
				} `json:"kubernetes"`
			} `json:"metadata"`
		} `json:"services"`
	}
	if err := json.Unmarshal(raw, &rc); err != nil {
		return false, err
	}
	for _, svc := range rc.Services {
		for _, src := range svc.Metadata.Kubernetes.Sources {
			if src.Kind == "Service" && src.Namespace == ns && src.Name == name {
				return true, nil
			}
		}
	}
	return false, nil
}

// waitInstalls waits until every router pod's installs of ns/name is want.
func waitInstalls(t *testing.T, r routes.Routers, ns, name string, want bool, pods ...corev1.Pod) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var pending []string
		for _, pod := range pods {
			got, err := installs(ctx, r, pod, ns, name)
			if err != nil || got != want {
				pending = append(pending, fmt.Sprintf("%s (%v)", pod.Name, err))
			}
		}
		if len(pending) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("router pods %v did not reach installs(%s/%s) = %v within two minutes", pending, ns, name, want)
		}
		time.Sleep(time.Second)
	}
}

// A held router is gone when the test that holds it ends. A replica still terminating answers
// no read of its API, and the operator, which reads every router pod with an address, refuses
// every retirement for it: the next test that reads the routers would read the refusal of the
// replica this one left, not of its own (the merge group of #1908, after a mutant's run of
// TestRetirementWaitsForEveryRouterInstall).
func TestAHeldRouterIsGoneWhenItsTestEnds(t *testing.T) {
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	var held *corev1.Pod
	t.Run("hold", func(t *testing.T) {
		endpoint, _ := apiProxy(t)
		held = heldRouter(t, kube, endpoint)
	})
	if held == nil {
		t.Fatal("the held router did not start")
	}
	p, err := kube.CoreV1().Pods(routerNamespace).Get(context.Background(), held.Name, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the held router %s is still there after its test ended (deletion %v, %v): the next test reads it", held.Name, p.GetDeletionTimestamp(), err)
	}
}

// The routes of an environment move from srv-r1 to srv-r2 while one router replica's provider
// lags, so that replica still routes to srv-r1. srv-r1 is not retired until that replica has
// installed the move, whatever the other replicas installed. The lagging replica has installed
// srv-r2 already (a second route led to it), so only its install of srv-r1 holds the
// retirement. Once srv-r1 is retiring, the barrier refuses a route back to it.
func TestRetirementWaitsForEveryRouterInstall(t *testing.T) {
	ctx := context.Background()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	reader := operatorRouters(t)
	endpoint, lag := apiProxy(t)
	held := heldRouter(t, kube, endpoint)
	list, err := kube.CoreV1().Pods(routerNamespace).List(ctx, metav1.ListOptions{LabelSelector: routerSelector})
	if err != nil {
		t.Fatal(err)
	}
	var routers, others []corev1.Pod
	for _, p := range list.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		routers = append(routers, p)
		if p.Name != held.Name {
			others = append(others, p)
		}
	}
	if len(routers) < 3 {
		t.Fatalf("the cell runs %d router pods, want the two of the chart and the held one", len(routers))
	}

	env := "routing-" + runID
	ns, err := namespace(ctx, "routing", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, ns); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: env, Generation: 1}
	rs := &roots.Store{Writes: writes(), Drained: reader.Drained}
	if err := rs.Open(ctx, env, ns); err != nil {
		t.Fatal(err)
	}
	revision := func(rev int64, content string) string {
		t.Helper()
		snapshot, fresh, err := rs.Prepare(ctx, env, 1, rev, []roots.Component{{Name: "srv", Content: content, GVR: services}})
		if err != nil {
			t.Fatal(err)
		}
		for _, root := range fresh {
			svc := backend(t, w, ns, root.Name)
			if err := rs.Ready(ctx, env, root.Name, svc.GetUID()); err != nil {
				t.Fatal(err)
			}
		}
		if err := rs.Confirm(ctx, env, 1, rev); err != nil {
			t.Fatal(err)
		}
		return snapshot["srv"]
	}
	setBackend := func(route *unstructured.Unstructured, to string) error {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
			t.Fatal(err)
		}
		list, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
		list[0].(map[string]any)["services"] = []any{map[string]any{"name": to, "port": int64(80)}}
		if err := unstructured.SetNestedSlice(route.Object, list, "spec", "routes"); err != nil {
			t.Fatal(err)
		}
		_, err := w.Update(ctx, route)
		return err
	}

	r1 := revision(1, "a")
	r2 := revision(2, "b")
	app := ingressRoute(ns, "app", "app", r1)
	next := ingressRoute(ns, "next", "next", r2)
	for _, route := range []*unstructured.Unstructured{app, next} {
		if _, err := w.Create(ctx, route); err != nil {
			t.Fatalf("IngressRoute %s: %v", route.GetName(), err)
		}
	}
	settle(t, w)
	waitInstalls(t, reader, ns, r1, true, routers...)
	waitInstalls(t, reader, ns, r2, true, routers...)

	// The held replica's provider stops; app moves to srv-r2 and next goes.
	lag.shut()
	if err := setBackend(app, r2); err != nil {
		t.Fatalf("IngressRoute app to %s: %v", r2, err)
	}
	if err := operatorClient(t).Delete(ctx, next); err != nil {
		t.Fatal(err)
	}
	settle(t, w)
	waitInstalls(t, reader, ns, r1, false, others...)
	waitInstalls(t, reader, ns, r2, true, others...)
	for _, name := range []string{r1, r2} {
		if ok, err := installs(ctx, reader, *held, ns, name); err != nil || !ok {
			t.Fatalf("the held router does not install %s while its provider is stopped (%v): the test proves nothing", name, err)
		}
	}

	_, err = rs.PlanRetire(ctx, env, 1, r1)
	switch {
	case err == nil:
		t.Fatalf("the retirement of %s was decided while router %s still routes to it", r1, held.Name)
	case !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), held.Name+" installs "+r1):
		t.Fatalf("the retirement of %s was refused, but not for router %s, which still routes to it: the test proves nothing: %v", r1, held.Name, err)
	}

	// The held replica's provider catches up: srv-r1 is retired.
	lag.reopen()
	waitInstalls(t, reader, ns, r1, false, *held)
	deadline := time.Now().Add(time.Minute)
	for {
		plan, err := rs.PlanRetire(ctx, env, 1, r1)
		if err == nil {
			if err := rs.CommitRetire(ctx, plan); err != nil {
				t.Fatalf("the retirement of %s: %v", r1, err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not retirable a minute after every router dropped it: %v", r1, err)
		}
		time.Sleep(time.Second)
	}

	// A route back to the retiring srv-r1 never lands.
	err = setBackend(app, r1)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), roots.ErrRouteNotLive.Error()) {
		t.Fatalf("the barrier did not refuse a route to the retiring %s: %v", r1, err)
	}
	// Nor does a Middleware that taps a request or a response to it.
	for _, side := range []string{"request", "response"} {
		tap := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"namespace": ns, "name": "tap-" + side},
			"spec": map[string]any{"tap": map[string]any{side: map[string]any{
				"service": map[string]any{"name": r1, "port": int64(80)},
			}}},
		}}
		_, err := w.Create(ctx, tap)
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), roots.ErrRouteNotLive.Error()) {
			t.Fatalf("the barrier did not refuse a Middleware that taps the %s to the retiring %s: %v", side, r1, err)
		}
	}
}

// mustSidecar is the in-flight sidecar of routes.NewSidecar.
func mustSidecar(t *testing.T, image string, listen, appPort int32) corev1.Container {
	t.Helper()
	c, err := routes.NewSidecar(image, listen, appPort)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// operatorRouters reads the router replicas as the operator does in a cell: its clientset and
// its port forward hold the production RBAC only, so a read the chart does not grant fails
// the test.
func operatorRouters(t *testing.T) routes.Routers {
	t.Helper()
	kube, err := kubernetes.NewForConfig(operatorCfg)
	if err != nil {
		t.Fatal(err)
	}
	return routes.Routers{Kube: kube, Dynamic: dyn, Config: operatorCfg, Namespace: routerNamespace, Selector: routerSelector, Port: routerAPIPort}
}
