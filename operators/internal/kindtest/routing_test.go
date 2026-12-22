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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/roots"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

const (
	routerNamespace = "traefik"
	routerSelector  = "app.kubernetes.io/name=traefik"
	// routerAPIPort is Traefik's internal entry point, where infra/helm/traefik/values.yaml
	// serves the API.
	routerAPIPort = "9000"
)

var (
	ingressRoutes = schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "ingressroutes"}
	services      = schema.GroupVersionResource{Version: "v1", Resource: "services"}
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
		ObjectMeta: metav1.ObjectMeta{Namespace: routerNamespace, Name: "traefik-held-" + runID, Labels: d.Spec.Template.Labels},
		Spec:       *d.Spec.Template.Spec.DeepCopy(),
	}
	c := &pod.Spec.Containers[0]
	c.Args = append(c.Args, "--providers.kubernetescrd.endpoint="+endpoint)
	if err := admin.Create(ctx, pod); err != nil {
		t.Fatalf("the held router: %v", err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), pod) })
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

// backend starts a pod behind a Service of the root's name, so that the routers install the
// Service (a Service without endpoints is not installed), and returns the Service.
func backend(t *testing.T, w *barrier.Writer, ns, name, image string) *unstructured.Unstructured {
	t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{"backend": name}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "server", Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
			Args:  []string{"--entrypoints.web.address=:8080", "--ping=true", "--ping.entrypoint=web"},
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
		}}},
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

// ingressRoute routes app.example to the Service named backend.
func ingressRoute(ns, backend string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": ns, "name": "app"},
		"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
			"match": "Host(`app-" + runID + ".example`)", "kind": "Rule",
			"services": []any{map[string]any{"name": backend, "port": int64(80)}},
		}}},
	}}
}

// installs tells whether a router pod's runtime configuration holds the service Traefik
// names for name's port 80 in ns.
func installs(ctx context.Context, kube kubernetes.Interface, pod, ns, name string) (bool, error) {
	raw, err := kube.CoreV1().Pods(routerNamespace).ProxyGet("http", pod, routerAPIPort, "/api/rawdata", nil).DoRaw(ctx)
	if err != nil {
		return false, err
	}
	var rc struct {
		Services map[string]json.RawMessage `json:"services"`
	}
	if err := json.Unmarshal(raw, &rc); err != nil {
		return false, err
	}
	_, ok := rc.Services[ns+"-"+name+"-80@kubernetescrd"]
	return ok, nil
}

// waitInstalls waits until every router pod's installs of ns/name is want.
func waitInstalls(t *testing.T, kube kubernetes.Interface, ns, name string, want bool, pods ...string) {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var pending []string
		for _, pod := range pods {
			got, err := installs(ctx, kube, pod, ns, name)
			if err != nil || got != want {
				pending = append(pending, fmt.Sprintf("%s (%v)", pod, err))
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

// The routes of an environment move from srv-r1 to srv-r2 while one router replica's provider
// lags, so that replica still routes to srv-r1. srv-r1 is not retired until that replica has
// installed the move, whatever the other replicas installed.
func TestRetirementWaitsForEveryRouterInstall(t *testing.T) {
	ctx := context.Background()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, lag := apiProxy(t)
	held := heldRouter(t, kube, endpoint)
	list, err := kube.CoreV1().Pods(routerNamespace).List(ctx, metav1.ListOptions{LabelSelector: routerSelector})
	if err != nil {
		t.Fatal(err)
	}
	var routers []string
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil {
			routers = append(routers, p.Name)
		}
	}
	if len(routers) < 3 {
		t.Fatalf("the cell runs router pods %v, want the two of the chart and the held one", routers)
	}
	image := held.Spec.Containers[0].Image

	env := "routing-" + runID
	ns, err := namespace(ctx, "routing", env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, env, 1, ns); err != nil {
		t.Fatal(err)
	}
	w := &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: env, Generation: 1}
	rs := &roots.Store{Writes: writes(), Drained: routes.Routers{
		Kube: kube, Dynamic: dyn, Namespace: routerNamespace, Selector: routerSelector, Port: routerAPIPort,
	}.Drained}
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
			svc := backend(t, w, ns, root.Name, image)
			if err := rs.Ready(ctx, env, root.Name, svc.GetUID()); err != nil {
				t.Fatal(err)
			}
		}
		if err := rs.Confirm(ctx, env, 1, rev); err != nil {
			t.Fatal(err)
		}
		return snapshot["srv"]
	}

	r1 := revision(1, "a")
	route := ingressRoute(ns, r1)
	if _, err := w.Create(ctx, route); err != nil {
		t.Fatalf("IngressRoute to %s: %v", r1, err)
	}
	waitInstalls(t, kube, ns, r1, true, routers...)

	// The held replica's provider stops; the routes move to srv-r2.
	lag.shut()
	r2 := revision(2, "b")
	if err := admin.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
		t.Fatal(err)
	}
	routesList, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	first := routesList[0].(map[string]any)
	first["services"] = []any{map[string]any{"name": r2, "port": int64(80)}}
	if err := unstructured.SetNestedSlice(route.Object, routesList, "spec", "routes"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Update(ctx, route); err != nil {
		t.Fatalf("IngressRoute to %s: %v", r2, err)
	}
	settle(t, w)
	var others []string
	for _, r := range routers {
		if r != held.Name {
			others = append(others, r)
		}
	}
	waitInstalls(t, kube, ns, r2, true, others...)
	waitInstalls(t, kube, ns, r1, false, others...)
	if ok, err := installs(ctx, kube, held.Name, ns, r1); err != nil || !ok {
		t.Fatalf("the held router dropped %s while its provider was stopped (%v): the test proves nothing", r1, err)
	}

	_, err = rs.PlanRetire(ctx, env, 1, r1)
	if !errors.Is(err, roots.ErrNotRetirable) || !strings.Contains(err.Error(), held.Name) {
		t.Fatalf("the retirement of %s was decided while router %s still routes to it: %v", r1, held.Name, err)
	}

	// The held replica's provider catches up: srv-r1 is retired.
	lag.reopen()
	waitInstalls(t, kube, ns, r1, false, held.Name)
	deadline := time.Now().Add(time.Minute)
	for {
		plan, err := rs.PlanRetire(ctx, env, 1, r1)
		if err == nil {
			if err := rs.CommitRetire(ctx, plan); err != nil {
				t.Fatalf("the retirement of %s: %v", r1, err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not retirable a minute after every router dropped it: %v", r1, err)
		}
		time.Sleep(time.Second)
	}
}
