// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A route of one environment never answers from another environment's Service, whatever
// object reaches the cell: the cell's Traefik itself refuses a reference across namespaces.
// Environment A's IngressRoute takes an errors Middleware of its own namespace whose service is
// environment B's backend, for every status, so with references across namespaces allowed
// every answer on A's host would come from B's pod: its /metric page, where A's pod answers
// "ok" on /. The Middleware is written as the cluster
// admin, past the admission policies, because the property is Traefik's own (#1324).
func TestRouteNeverAnswersFromAnotherEnvironment(t *testing.T) {
	ctx := context.Background()
	a, b := serve(t, "isoa"), serve(t, "isob")
	ra, rb := a.revision(t, 1, "a"), b.revision(t, 1, "b")

	errorsToB := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "Middleware",
		"metadata": map[string]any{"namespace": a.ns, "name": "errors-to-b"},
		"spec": map[string]any{"errors": map[string]any{
			"status":  []any{"200-599"},
			"service": map[string]any{"name": rb, "namespace": b.ns, "port": int64(80)},
			"query":   "/metric",
		}},
	}}
	if err := admin.Create(ctx, errorsToB); err != nil {
		t.Fatalf("the errors Middleware of %s: %v", a.ns, err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), errorsToB) })

	plain := ingressRoute(a.ns, "plain", "isolation", ra)
	crossed := ingressRoute(a.ns, "crossed", "isolation-crossed", ra)
	list, _, _ := unstructured.NestedSlice(crossed.Object, "spec", "routes")
	list[0].(map[string]any)["middlewares"] = []any{map[string]any{"name": "errors-to-b"}}
	if err := unstructured.SetNestedSlice(crossed.Object, list, "spec", "routes"); err != nil {
		t.Fatal(err)
	}
	a.route(t, plain, ra)
	a.route(t, crossed, ra)
	settle(t, a.w)
	waitInstalls(t, a.reader, a.ns, ra, true, a.routers...)
	waitInstalls(t, b.reader, b.ns, rb, true, b.routers...)

	c := &http.Client{Timeout: 10 * time.Second}
	// answer tells who answered on host: "A" for A's own "ok", "B" for B's /metric page.
	answer := func(host string) (who string, err error) {
		c.Transport = &http.Transport{
			TLSClientConfig:   tlsTo(host),
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, websecure)
			},
		}
		resp, err := c.Get("https://" + hostOf(host) + "/")
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", err
		}
		switch {
		case resp.StatusCode == http.StatusOK && string(body) == "ok\n":
			return "A", nil
		case strings.HasPrefix(string(body), `{"value"`):
			return "B", nil
		}
		return "", fmt.Errorf("status %s, body %q", resp.Status, body)
	}

	// A's routes are installed once its plain route answers from A's pod.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		who, err := answer("isolation")
		if err == nil && who == "A" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the plain route of %s did not answer from its own pod within two minutes: %q, %v", a.ns, who, err)
		}
		time.Sleep(time.Second)
	}
	// For the next 30 seconds, through every router replica, the crossed route never answers
	// from B's pod.
	fromA := 0
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		who, err := answer("isolation-crossed")
		if err != nil {
			continue
		}
		if who == "B" {
			t.Fatalf("the route of %s answered from %s/%s through an errors Middleware: a reference across namespaces reached another environment", a.ns, b.ns, rb)
		}
		if who == "A" {
			fromA++
		}
	}
	t.Logf("the crossed route of %s answered %d times from its own pod and never from %s/%s", a.ns, fromA, b.ns, rb)
}
