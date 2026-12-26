// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/operators/internal/scaletozero"
)

// errOrYes says yes for a nil error and the error otherwise.
func errOrYes(err error) string {
	if err == nil {
		return "yes"
	}
	return err.Error()
}

// interceptorRouteGVK is the kind keda-add-ons-http 0.16.1 routes and counts requests by.
var interceptorRouteGVK = schema.GroupVersionKind{Group: "http.keda.sh", Version: "v1beta1", Kind: "InterceptorRoute"}

// The objects the API renders for a server that scales to zero (api/internal/manifests,
// buildInterceptorRoute, buildRouteHeader, buildScaledObject and buildEnvironmentRouting's
// interceptor Service, an ExternalName to the interceptor), reduced to what the
// interceptor and Traefik read. The InterceptorRoute matches only the X-LoopScale-Route header
// with its own namespace and name; the route Middleware writes that header on every route of
// the IngressRoute, one route per host, over whatever the client sent.
func scaleToZeroObjects(ns, app string, hosts ...string) []*unstructured.Unstructured {
	routeValue := ns + "/" + app
	route := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"target":    map[string]any{"service": app, "port": int64(8080)},
			"coldStart": map[string]any{"maxPendingRequests": int64(500), "overflow": "Reject"},
			"rules": []any{map[string]any{"headers": []any{
				map[string]any{"name": "X-LoopScale-Route", "value": routeValue},
			}}},
			"scalingMetric": map[string]any{"concurrency": map[string]any{"targetValue": int64(100)}},
			"staticRoutes": []any{map[string]any{
				"rules":        []any{map[string]any{"paths": []any{map[string]any{"value": "/health"}}}},
				"response":     map[string]any{"statusCode": int64(200), "headers": map[string]any{"X-LoopScale-Scaled-To-Zero": "true"}},
				"responseMode": "WhenUnavailable",
			}},
		},
	}}
	route.SetGroupVersionKind(interceptorRouteGVK)
	route.SetNamespace(ns)
	route.SetName(app)

	so := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"name": app},
			"minReplicaCount": int64(0), "maxReplicaCount": int64(3),
			"pollingInterval": int64(5), "cooldownPeriod": int64(300),
			"triggers": []any{map[string]any{
				"type": "external-push",
				"metadata": map[string]any{
					"scalerAddress":    "keda-add-ons-http-external-scaler.keda:9090",
					"interceptorRoute": app,
				},
			}},
		},
	}}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	so.SetNamespace(ns)
	so.SetName(scalebounds.ScaledObjectName(app))

	header := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
		"metadata": map[string]any{"namespace": ns, "name": app + "-route"},
		"spec": map[string]any{"headers": map[string]any{
			"customRequestHeaders": map[string]any{"X-LoopScale-Route": routeValue},
		}},
	}}

	routes := make([]any, 0, len(hosts))
	for _, host := range hosts {
		routes = append(routes, map[string]any{
			"match": "Host(`" + host + "`)", "kind": "Rule",
			"middlewares": []any{map[string]any{"name": app + "-route", "namespace": ns}},
			"services":    []any{map[string]any{"name": "interceptor", "port": int64(8080)}},
		})
	}
	ingress := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": ns, "name": app},
		"spec":     map[string]any{"entryPoints": []any{"websecure"}, "routes": routes},
	}}
	interceptor := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"namespace": ns, "name": "interceptor"},
		"spec": map[string]any{
			"type":         "ExternalName",
			"externalName": "keda-add-ons-http-interceptor-proxy.keda.svc.cluster.local",
			"ports":        []any{map[string]any{"port": int64(8080), "targetPort": int64(8080), "protocol": "TCP"}},
		},
	}}
	return []*unstructured.Unstructured{route, so, header, interceptor, ingress}
}

// throughTraefik sends GET path to host on Traefik's websecure entry point, with the extra
// request headers given.
func throughTraefik(t *testing.T, host, path string, header http.Header, timeout time.Duration) (*http.Response, string) {
	t.Helper()
	c := &http.Client{Timeout: timeout, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{ServerName: host, InsecureSkipVerify: true}, //nolint:gosec // Traefik's self-signed default certificate in kind
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
	}}
	req, err := http.NewRequest(http.MethodGet, "https://"+host+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("GET https://%s%s: %v", host, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the answer of %s%s: %v", host, path, err)
	}
	return resp, string(body)
}

// appEcho is what the backend's /echo answers: the Host and headers that reached the app.
type appEcho struct {
	Host            string `json:"host"`
	XForwardedHost  string `json:"x_forwarded_host"`
	XLoopScaleRoute string `json:"x_loopscale_route"`
}

func echoThroughTraefik(t *testing.T, host string, header http.Header) appEcho {
	t.Helper()
	resp, body := throughTraefik(t, host, "/echo", header, 3*time.Minute)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET https://%s/echo got %d %q, want the app's 200", host, resp.StatusCode, body)
	}
	var e appEcho
	if err := json.Unmarshal([]byte(body), &e); err != nil {
		t.Fatalf("GET https://%s/echo answered %q, not the app's echo: %v", host, body, err)
	}
	return e
}

// zeroServer creates a Deployment at zero replicas, its Service and the scale-to-zero objects
// for the hosts given.
func zeroServer(t *testing.T, ns, app string, hosts ...string) {
	t.Helper()
	ctx := context.Background()
	if err := admin.Create(ctx, backendDeployment(t, ns, app, 0)); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: app},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": app},
			Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080)}}},
	}
	if err := admin.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	for _, obj := range scaleToZeroObjects(ns, app, hosts...) {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
}

// An InterceptorRoute's Ready condition says only that the add-on read it. What proves the
// route is that a request through Traefik and the interceptor reaches the app: at zero
// replicas the interceptor holds it, the HTTP trigger wakes the Deployment, and the app's own
// answer comes back, by the app's generated host and by a custom domain, with the Host the
// client asked for. A client that sends another environment's X-LoopScale-Route reaches only
// the app its host leads to: the route Middleware writes the header over the client's, and the
// other environment's app stays at zero. The health path answers from the route without waking
// the app.
func TestInterceptorRouteWakesTheAppAndForwardsTheRequest(t *testing.T) {
	victim := scaledEnvironment(t, "irvictim")
	zeroServer(t, victim.ns, "web", hostOf("irvictim"))
	s := scaledEnvironment(t, "irwake")
	appsHost, customHost := hostOf("irwake"), hostOf("irwake-custom")
	zeroServer(t, s.ns, "web", appsHost, customHost)

	// Traefik and the interceptor load the routes; until then the health path is not served.
	var health *http.Response
	eventually(t, "the health path answers from the route", 2*time.Minute, func() bool {
		resp, _ := throughTraefik(t, appsHost, "/health", nil, 10*time.Second)
		health = resp
		return resp.StatusCode == http.StatusOK
	})
	if got := health.Header.Get("X-LoopScale-Scaled-To-Zero"); got != "true" {
		t.Fatalf("the health path answered without X-LoopScale-Scaled-To-Zero (%q): it reached something other than the static route", got)
	}
	eventually(t, "the victim's health path answers from its route", 2*time.Minute, func() bool {
		resp, _ := throughTraefik(t, hostOf("irvictim"), "/health", nil, 10*time.Second)
		return resp.StatusCode == http.StatusOK && resp.Header.Get("X-LoopScale-Scaled-To-Zero") == "true"
	})
	if n := replicasOf(t, s.ns, "web"); n != 0 {
		t.Fatalf("the health path woke the app to %d replicas", n)
	}

	// The backend sets X-Proto on every answer of /; the interceptor and Traefik do not.
	resp, body := throughTraefik(t, appsHost, "/", nil, 3*time.Minute)
	if resp.StatusCode != http.StatusOK || body != "ok\n" || resp.Header.Get("X-Proto") == "" {
		// A 404 of Traefik and one of the interceptor read the same: ask each hop, right after,
		// whether it routes the app.
		routed := operatorRouters(t).ServesService(context.Background(), s.ns, "Host(`"+appsHost+"`)", "websecure", "interceptor")
		intercepted := interceptorProbe(context.Background(), scaletozero.App{Namespace: s.ns, Name: "web"})
		t.Fatalf("the request at zero got %d %q (X-Proto %q), want the app's own 200 ok; headers %v; "+
			"every router routes the host to the interceptor: %v; the interceptor routes the app: %v",
			resp.StatusCode, body, resp.Header.Get("X-Proto"), resp.Header, errOrYes(routed), errOrYes(intercepted))
	}
	if n := replicasOf(t, s.ns, "web"); n < 1 {
		t.Fatalf("the app answered with %d replicas", n)
	}

	own := s.ns + "/web"
	for _, host := range []string{appsHost, customHost} {
		got := echoThroughTraefik(t, host, nil)
		want := appEcho{Host: host, XForwardedHost: host, XLoopScaleRoute: own}
		if got != want {
			t.Fatalf("by %s the app saw %+v, want %+v", host, got, want)
		}
	}

	// The forged header: the client names the victim's route on its own host.
	forged := http.Header{"X-LoopScale-Route": {victim.ns + "/web"}}
	for _, host := range []string{appsHost, customHost} {
		got := echoThroughTraefik(t, host, forged)
		if got.XLoopScaleRoute != own || got.Host != host {
			t.Fatalf("with a forged X-LoopScale-Route by %s the app saw %+v, want the header %q written over the client's", host, got, own)
		}
	}
	if n := replicasOf(t, victim.ns, "web"); n != 0 {
		t.Fatalf("a forged X-LoopScale-Route woke the other environment's app to %d replicas", n)
	}
}
