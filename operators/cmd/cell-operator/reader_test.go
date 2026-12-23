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

// The status reporter's reads are bounded by their transport, the discovery of the
// resource's mapping included, which runs before the read and outside its context.
func TestStatusReaderBoundsEveryRequest(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader, err := statusReader(hungAPIServer(t), scheme, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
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
	case <-guard.C:
		t.Fatal("a list from an API server that answers nothing is still waiting after a minute")
	}
}
