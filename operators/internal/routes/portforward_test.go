// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// stalledAPIServer accepts the port forward's upgrade request and never answers it. It reports
// each request it receives, and each connection its client closes.
func stalledAPIServer(t *testing.T) (routes.Routers, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	received, closed := make(chan struct{}, 4), make(chan struct{}, 4)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
		select {
		case <-r.Context().Done():
			closed <- struct{}{}
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	cfg := &rest.Config{Host: srv.URL}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return routes.Routers{Kube: kube, Config: cfg, Namespace: routerNS, Port: "9001"}, received, closed
}

func within(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen within 5s", what)
	}
}

// A read of a replica whose API server stalls the port forward's upgrade ends with the read,
// and so does the connection it opened: a stalled read neither blocks the drain check nor
// leaves a connection behind.
func TestStalledPortForwardIsClosedWithTheRead(t *testing.T) {
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: routerNS, Name: "traefik-a"}}
	t.Run("cancelled", func(t *testing.T) {
		r, received, closed := stalledAPIServer(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if _, err := r.Rawdata(ctx, pod); err == nil {
				t.Error("a stalled read answered")
			}
		}()
		within(t, received, "the upgrade request")
		cancel()
		within(t, done, "the end of the read after its cancellation")
		within(t, closed, "the close of the stalled connection")
	})
	t.Run("bounded", func(t *testing.T) {
		r, received, closed := stalledAPIServer(t)
		r.ReadTimeout = 200 * time.Millisecond
		done := make(chan struct{})
		go func() {
			defer close(done)
			if _, err := r.Rawdata(context.Background(), pod); err == nil {
				t.Error("a stalled read answered")
			}
		}()
		within(t, received, "the upgrade request")
		within(t, done, "the end of a read with no deadline of its own")
		within(t, closed, "the close of the stalled connection")
	})
}
