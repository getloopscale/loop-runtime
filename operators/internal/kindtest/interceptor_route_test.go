// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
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
)

// interceptorRouteGVK is the kind keda-add-ons-http 0.16.1 routes and counts requests by.
var interceptorRouteGVK = schema.GroupVersionKind{Group: "http.keda.sh", Version: "v1beta1", Kind: "InterceptorRoute"}

// The objects the API renders for a server that scales to zero (api/internal/manifests,
// buildInterceptorRoute and buildScaledObject), reduced to what the interceptor reads.
func scaleToZeroObjects(ns, app, host string) []*unstructured.Unstructured {
	route := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"target":        map[string]any{"service": app, "port": int64(8080)},
			"coldStart":     map[string]any{"maxPendingRequests": int64(500), "overflow": "Reject"},
			"rules":         []any{map[string]any{"hosts": []any{host}}},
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

	ingress := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": map[string]any{"namespace": ns, "name": app},
		"spec": map[string]any{"entryPoints": []any{"websecure"}, "routes": []any{map[string]any{
			"match": "Host(`" + host + "`)", "kind": "Rule",
			"services": []any{map[string]any{"name": "keda-add-ons-http-interceptor-proxy", "namespace": "keda", "port": int64(8080)}},
		}}},
	}}
	return []*unstructured.Unstructured{route, so, ingress}
}

// getThroughTraefik sends GET path to hostOf(name) on Traefik's websecure entry point.
func getThroughTraefik(t *testing.T, name, path string, timeout time.Duration) (*http.Response, string) {
	t.Helper()
	host := hostOf(name)
	c := &http.Client{Timeout: timeout, Transport: &http.Transport{
		TLSClientConfig: tlsTo(name),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, websecure)
		},
	}}
	resp, err := c.Get("https://" + host + path)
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

// An InterceptorRoute's Ready condition says only that the add-on read it. What proves the
// route is that a request through Traefik and the interceptor reaches the app: at zero
// replicas the interceptor holds it, the HTTP trigger wakes the Deployment, and the app's own
// answer comes back. The health path answers from the route without waking the app.
func TestInterceptorRouteWakesTheAppAndForwardsTheRequest(t *testing.T) {
	ctx := context.Background()
	s := scaledEnvironment(t, "irwake")
	if err := admin.Create(ctx, backendDeployment(t, s.ns, "web", 0)); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.ns, Name: "web"},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "web"},
			Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080)}}},
	}
	if err := admin.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	for _, obj := range scaleToZeroObjects(s.ns, "web", hostOf("irwake")) {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}

	// Traefik and the interceptor load the route; until then the health path is not served.
	var health *http.Response
	eventually(t, "the health path answers from the route", 2*time.Minute, func() bool {
		resp, _ := getThroughTraefik(t, "irwake", "/health", 10*time.Second)
		health = resp
		return resp.StatusCode == http.StatusOK
	})
	if got := health.Header.Get("X-LoopScale-Scaled-To-Zero"); got != "true" {
		t.Fatalf("the health path answered without X-LoopScale-Scaled-To-Zero (%q): it reached something other than the static route", got)
	}
	if n := replicasOf(t, s.ns, "web"); n != 0 {
		t.Fatalf("the health path woke the app to %d replicas", n)
	}

	// The backend sets X-Proto on every answer of /; the interceptor and Traefik do not.
	resp, body := getThroughTraefik(t, "irwake", "/", 3*time.Minute)
	if resp.StatusCode != http.StatusOK || body != "ok\n" || resp.Header.Get("X-Proto") == "" {
		t.Fatalf("the request at zero got %d %q (X-Proto %q), want the app's own 200 ok", resp.StatusCode, body, resp.Header.Get("X-Proto"))
	}
	if n := replicasOf(t, s.ns, "web"); n < 1 {
		t.Fatalf("the app answered with %d replicas", n)
	}
}
