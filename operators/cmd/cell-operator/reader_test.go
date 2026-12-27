// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// hungAPIServer answers no request: each one waits until its client gives up.
func hungAPIServer(t *testing.T) *rest.Config {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return &rest.Config{Host: srv.URL}
}

// The delivery's requests are bounded by their transport, the discovery of the resource's
// mapping included, which runs before the request and outside its context.
func TestBoundedClientBoundsEveryRequest(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader, err := boundedClient(hungAPIServer(t), scheme, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		var regs loopruntimev1.EnvironmentRegistrationList
		done <- reader.List(context.Background(), &regs, client.InNamespace("loop-runtime-system"))
	}()
	guard := time.NewTimer(time.Minute)
	defer guard.Stop()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a list from an API server that answers nothing succeeded")
		}
		// The bound is the timeout given: the list ends no sooner, and well before ten
		// times it.
		if took := time.Since(start); took < 200*time.Millisecond || took >= 2*time.Second {
			t.Fatalf("the list ended after %s, want at least 200ms and below 2s", took)
		}
	case <-guard.C:
		t.Fatal("a list from an API server that answers nothing is still waiting after a minute")
	}
}

// The reporter the binary adds reads through the bounded reader, and the settings valid
// before the reporter came (a backoff below the status interval) still build it.
func TestAddDeliveryGivesTheReporterTheBoundedReader(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig([]string{
		"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example", "--credentials-dir=/var/run/cell",
		"--poll-interval=5s", "--max-backoff=5s", "--request-timeout=200ms", "--health-probe-bind-address=0",
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(hungAPIServer(t), managerOptions(cfg, scheme))
	if err != nil {
		t.Fatal(err)
	}
	_, reporter, err := addDelivery(mgr, cfg, newElectionGateway(func() bool { return true }), nil)
	if err != nil {
		t.Fatalf("addDelivery = %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := reporter.Report(context.Background())
		done <- err
	}()
	guard := time.NewTimer(time.Minute)
	defer guard.Stop()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a report against an API server that answers nothing succeeded")
		}
	case <-guard.C:
		t.Fatal("a report against an API server that answers nothing is still waiting after a minute")
	}
}
