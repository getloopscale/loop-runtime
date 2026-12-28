// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// renderedRouteMiddlewares are the Middlewares the API renders on the route of an app with a
// body cap, as api/internal/manifests pins them in its direct-manual cell delivery fixture:
// the specs in the order the route names them.
func renderedRouteMiddlewares(t *testing.T) []map[string]any {
	t.Helper()
	path := filepath.Join(celltest.RepoRoot(), "api", "internal", "manifests", "testdata", "cell-delivery", "direct-manual.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	specs := map[string]map[string]any{}
	var names []string
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		var doc map[string]any
		if err := decoder.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode %s: %v", path, err)
		}
		obj := unstructured.Unstructured{Object: doc}
		switch obj.GetKind() {
		case "Middleware":
			spec, _, _ := unstructured.NestedMap(doc, "spec")
			specs[obj.GetName()] = spec
		case "IngressRoute":
			if names != nil {
				continue
			}
			list, _, _ := unstructured.NestedSlice(doc, "spec", "routes")
			if len(list) == 0 {
				t.Fatalf("IngressRoute %s of %s has no route", obj.GetName(), path)
			}
			mws, _, _ := unstructured.NestedSlice(list[0].(map[string]any), "middlewares")
			names = []string{}
			for _, m := range mws {
				names = append(names, m.(map[string]any)["name"].(string))
			}
		}
	}
	var chain []map[string]any
	for _, name := range names {
		spec, ok := specs[name]
		if !ok {
			t.Fatalf("the route of %s names Middleware %s, which the fixture does not hold", path, name)
		}
		chain = append(chain, spec)
	}
	if len(chain) == 0 {
		t.Fatalf("the route of %s names no Middleware: the fixture has no body cap", path)
	}
	return chain
}

// serversOf are the URLs a router pod balances Service ns/name to.
func serversOf(ctx context.Context, r routes.Routers, pod corev1.Pod, ns, name string) ([]string, error) {
	raw, err := r.Rawdata(ctx, pod)
	if err != nil {
		return nil, err
	}
	var rc struct {
		Services map[string]struct {
			LoadBalancer struct {
				Servers []struct{ URL string } `json:"servers"`
			} `json:"loadBalancer"`
			Metadata struct {
				Kubernetes struct {
					Sources []struct{ Kind, Namespace, Name string } `json:"sources"`
				} `json:"kubernetes"`
			} `json:"metadata"`
		} `json:"services"`
	}
	if err := json.Unmarshal(raw, &rc); err != nil {
		return nil, err
	}
	for _, svc := range rc.Services {
		for _, src := range svc.Metadata.Kubernetes.Sources {
			if src.Kind == "Service" && src.Namespace == ns && src.Name == name {
				var urls []string
				for _, s := range svc.LoadBalancer.Servers {
					urls = append(urls, s.URL)
				}
				return urls, nil
			}
		}
	}
	return nil, nil
}

// One of the two pods of an app dies at once, with no grace, as the kubelet kills a pod it
// evicts for its disk (#1838), while one router replica still balances to it: its provider
// lags, as a router does between the kill and the EndpointSlice update reaching it. The app's
// route carries the Middlewares the API renders for it. Every request, a POST with a body past
// the buffering's memory bound, is answered 200 with its whole body, the held replica's
// included: the router sends the request it could not deliver to the dead pod to the live one,
// within the client's 10 seconds, and never delivers a body short or empty.
func TestARequestBalancedToADeadPodIsServedByTheLiveOne(t *testing.T) {
	ctx := context.Background()
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	endpoint, lag := apiProxy(t)
	held := heldRouter(t, kube, endpoint)
	s := serve(t, "deadpod")
	svc := s.revision(t, 1, "a")

	// The second pod of the app, behind the same Service: the backend app alone on the
	// Service's port, with no in-flight sidecar. An eviction kills every container of a pod at
	// once; a sidecar that outlived the app here would answer 503 for it, which no router
	// could tell from an answer of the app.
	live := &corev1.Pod{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: s.ns, Name: svc}, live); err != nil {
		t.Fatal(err)
	}
	app := *live.Spec.Containers[0].DeepCopy()
	app.Args = []string{"-listen=0.0.0.0:8080"}
	app.Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}}
	app.VolumeMounts = nil
	doomed := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.ns, Name: svc + "-b", Labels: live.Labels},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{app}},
	}
	if err := admin.Create(ctx, doomed); err != nil {
		t.Fatalf("the second pod of %s: %v", svc, err)
	}

	var refs []any
	for i, spec := range renderedRouteMiddlewares(t) {
		name := fmt.Sprintf("web-mw-%d", i)
		mw := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
			"metadata": map[string]any{"namespace": s.ns, "name": name},
			"spec":     spec,
		}}
		if _, err := s.w.Create(ctx, mw); err != nil {
			t.Fatalf("Middleware %s: %v", name, err)
		}
		refs = append(refs, map[string]any{"name": name, "namespace": s.ns})
	}
	route := ingressRoute(s.ns, "web", "web", svc)
	list, _, _ := unstructured.NestedSlice(route.Object, "spec", "routes")
	list[0].(map[string]any)["middlewares"] = refs
	if err := unstructured.SetNestedSlice(route.Object, list, "spec", "routes"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.w.Create(ctx, route); err != nil {
		t.Fatalf("IngressRoute web: %v", err)
	}
	settle(t, s.w)

	// Every router, the held one among them (serve listed it), balances the route to both pods.
	routers := s.routers
	var doomedURL string
	deadline := time.Now().Add(3 * time.Minute)
	for {
		p := &corev1.Pod{}
		if err := admin.Get(ctx, client.ObjectKeyFromObject(doomed), p); err != nil {
			t.Fatal(err)
		}
		if p.Status.PodIP != "" {
			doomedURL = "http://" + net.JoinHostPort(p.Status.PodIP, "8080")
		}
		pending := ""
		for _, r := range routers {
			urls, err := serversOf(ctx, s.reader, r, s.ns, svc)
			if err != nil || len(urls) != 2 || (doomedURL != "" && !strings.Contains(strings.Join(urls, " "), doomedURL)) {
				pending = fmt.Sprintf("%s balances %s to %v (%v)", r.Name, svc, urls, err)
				break
			}
		}
		if doomedURL != "" && pending == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the routers do not balance %s to both pods within three minutes: %s", svc, pending)
		}
		time.Sleep(time.Second)
	}

	// The held replica's provider stops; the second pod dies with no grace and is gone.
	lag.shut()
	zero := int64(0)
	if err := admin.Delete(ctx, doomed, &client.DeleteOptions{GracePeriodSeconds: &zero}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Minute)
	for {
		err := admin.Get(ctx, client.ObjectKeyFromObject(doomed), &corev1.Pod{})
		if apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pod %s is not gone two minutes after its deletion: %v", doomed.Name, err)
		}
		time.Sleep(time.Second)
	}
	urls, err := serversOf(ctx, s.reader, *held, s.ns, svc)
	if err != nil || !strings.Contains(strings.Join(urls, " "), doomedURL) {
		t.Fatalf("the held router balances %s to %v, not to the dead %s (%v): the test proves nothing", svc, urls, doomedURL, err)
	}

	transport := &http.Transport{
		TLSClientConfig: tlsTo("web"),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
		// A new connection per request, so each one is balanced across the router replicas.
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	hc := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	// Past 1 MiB the buffering Middleware keeps the body on disk, not in memory.
	body := bytes.Repeat([]byte("x"), 2<<20)
	// The kubelet stops the deleted pod's container a moment after its object is gone, and
	// until then it answers: an answer of it is an answer. The requests go on until the live
	// pod has answered 30 in a row, 5 of them through the held router, which still balances
	// to the dead pod; each one must be a 200 with the whole body.
	byRouter := map[string]int{}
	inARow, heldInARow := 0, 0
	for i := 0; inARow < 30 || heldInARow < 5; i++ {
		if i == 300 {
			t.Fatalf("300 requests and the live pod %s has not answered 30 in a row, 5 through the held router %s (answers by router %v)",
				live.Name, held.Name, byRouter)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+hostOf("web")+"/length", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("request %d, %d answered by the live pod in a row before it (answers by router %v): %v", i, inARow, byRouter, err)
		}
		answer, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		got, _ := strconv.Atoi(strings.TrimSpace(string(answer)))
		pod, router := resp.Header.Get("X-Pod"), resp.Header.Get("X-Router")
		if resp.StatusCode != http.StatusOK || got != len(body) || (pod != live.Name && pod != doomed.Name) {
			t.Fatalf("request %d, %d answered by the live pod in a row before it (answers by router %v): %d from %q via %q, %q",
				i, inARow, byRouter, resp.StatusCode, pod, router, answer[:min(len(answer), 200)])
		}
		byRouter[router]++
		if pod != live.Name {
			inARow, heldInARow = 0, 0
			continue
		}
		inARow++
		if router == held.Name {
			heldInARow++
		}
	}
	urls, err = serversOf(ctx, s.reader, *held, s.ns, svc)
	if err != nil || !strings.Contains(strings.Join(urls, " "), doomedURL) {
		t.Fatalf("the held router stopped balancing %s to the dead %s during the requests (%v, %v): the test proves nothing", svc, doomedURL, urls, err)
	}
}
