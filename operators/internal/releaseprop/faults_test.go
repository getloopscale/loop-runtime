// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// server counts the requests that reach it and answers 201.
func server(t *testing.T) (*rest.Config, *atomic.Int32) {
	t.Helper()
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		seen.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	return &rest.Config{Host: srv.URL}, &seen
}

func send(t *testing.T, cfg *rest.Config, method, path, query, body string) error {
	t.Helper()
	rt, err := rest.TransportFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, cfg.Host+path+query, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Audit-ID", "attempt-1")
	resp, err := rt.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestInjectorCountsWritesOnly(t *testing.T) {
	cfg, seen := server(t)
	in := NewInjector("release-uid", 3, nil)
	op := in.Operator(cfg)
	for _, r := range []struct{ method, query string }{
		{http.MethodGet, ""}, {http.MethodPatch, "?dryRun=All"}, {http.MethodPost, ""}, {http.MethodDelete, ""},
	} {
		if err := send(t, op, r.method, "/api/v1/namespaces/env/configmaps/web", r.query, "{}"); err != nil {
			t.Fatal(err)
		}
	}
	if in.Writes() != 2 || seen.Load() != 4 {
		t.Fatalf("counted %d writes of %d requests sent, want 2 of 4", in.Writes(), seen.Load())
	}
}

func TestInjectorFaults(t *testing.T) {
	for _, tc := range []struct {
		kind FaultKind
		err  error
		// reached: the faulty write reached the server; dead: the next request does not.
		reached, dead bool
	}{
		{FaultRefuse, ErrRefused, false, false},
		{FaultLoseAnswer, ErrAnswerLost, true, false},
		{FaultCrashBeforeAnswer, ErrCrashed, true, true},
		{FaultCrashAfterAnswer, nil, true, true},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			cfg, seen := server(t)
			in := NewInjector("release-uid", 1, []Fault{{Write: 2, Kind: tc.kind}})
			op := in.Operator(cfg)
			path := "/apis/apps/v1/namespaces/env/deployments"
			if err := send(t, op, http.MethodPost, path, "", `{"metadata":{"name":"one"}}`); err != nil {
				t.Fatal(err)
			}
			err := send(t, op, http.MethodPost, path, "", `{"metadata":{"name":"two"}}`)
			if !errors.Is(err, tc.err) && (tc.err != nil || err != nil) {
				t.Fatalf("the faulty write answered %v, want %v", err, tc.err)
			}
			if got := seen.Load() == 2; got != tc.reached {
				t.Fatalf("the faulty write reached the server: %t, want %t", got, tc.reached)
			}
			before := seen.Load()
			err = send(t, op, http.MethodGet, path+"/two", "", "")
			if dead := errors.Is(err, ErrCrashed) && seen.Load() == before; dead != tc.dead {
				t.Fatalf("after the fault the operator is stopped: %t, want %t (err %v)", dead, tc.dead, err)
			}
			// A new operator of the same release is not stopped by the crash of the first.
			if err := send(t, in.Operator(cfg), http.MethodGet, path+"/two", "", ""); err != nil {
				t.Fatalf("a new operator: %v", err)
			}
			if f := in.Fired(); len(f) != 1 || f[0] != (Fault{Write: 2, Kind: tc.kind}) {
				t.Fatalf("fired %v", f)
			}
		})
	}
}

func TestEffectDescribesTheWrite(t *testing.T) {
	cfg, _ := server(t)
	in := NewInjector("release-uid", 4, []Fault{{Write: 3, Kind: FaultLoseAnswer}})
	op := in.Operator(cfg)
	if err := send(t, op, http.MethodPost, "/apis/apps/v1/namespaces/env/deployments", "",
		`{"metadata":{"name":"web","ownerReferences":[{"apiVersion":"runtime.getloopscale.com/v1","kind":"OwnershipRoot","name":"web-r4","uid":"root-uid"}]}}`); err != nil {
		t.Fatal(err)
	}
	if err := send(t, op, http.MethodPut, "/apis/apps/v1/namespaces/env/deployments/web/scale", "",
		`{"metadata":{"name":"web","uid":"dep-uid","resourceVersion":"7"}}`); err != nil {
		t.Fatal(err)
	}
	if err := send(t, op, http.MethodDelete, "/apis/runtime.getloopscale.com/v1/namespaces/env/ownershiproots/web-r3", "",
		`{"preconditions":{"uid":"old-root","resourceVersion":"9"},"propagationPolicy":"Foreground"}`); !errors.Is(err, ErrAnswerLost) {
		t.Fatalf("the third write answered %v", err)
	}
	got := in.Effects()
	want := []Effect{
		{Verb: "create", GVR: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, Namespace: "env", Name: "web",
			OwnerRoot: "root-uid", ReleaseUID: "release-uid", Revision: 4, Attempt: "attempt-1", Outcome: OutcomeStored, Code: 201},
		{Verb: "update", GVR: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, Subresource: "scale", Namespace: "env", Name: "web",
			PreconditionUID: "dep-uid", PreconditionRV: "7", ReleaseUID: "release-uid", Revision: 4, Attempt: "attempt-1", Outcome: OutcomeStored, Code: 201},
		{Verb: "delete", GVR: schema.GroupVersionResource{Group: "runtime.getloopscale.com", Version: "v1", Resource: "ownershiproots"}, Namespace: "env", Name: "web-r3",
			PreconditionUID: "old-root", PreconditionRV: "9", ReleaseUID: "release-uid", Revision: 4, Attempt: "attempt-1", Outcome: OutcomeUnknown},
	}
	if len(got) != len(want) {
		t.Fatalf("effects %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("effect %d:\n got %s\nwant %s", i, got[i], want[i])
		}
	}
}
