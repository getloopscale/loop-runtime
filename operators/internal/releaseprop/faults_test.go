// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseprop

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/releaseapply"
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
	req.Header.Set("Content-Type", "application/json")
	resp, err := rt.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func operatorOf(t *testing.T, in *Injector, cfg *rest.Config) *rest.Config {
	t.Helper()
	op, err := in.Operator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func TestInjectorCountsWritesOnly(t *testing.T) {
	cfg, seen := server(t)
	in := NewInjector(nil)
	op := operatorOf(t, in, cfg)
	// A DELETE carries its dry run in its DeleteOptions, as the dynamic client sends it.
	for _, r := range []struct{ method, query, body string }{
		{http.MethodGet, "", "{}"}, {http.MethodPatch, "?dryRun=All", "{}"}, {http.MethodPost, "", "{}"}, {http.MethodDelete, "", "{}"},
		{http.MethodDelete, "", `{"kind":"DeleteOptions","apiVersion":"v1","dryRun":["All"]}`},
	} {
		if err := send(t, op, r.method, "/api/v1/namespaces/env/configmaps/web", r.query, r.body); err != nil {
			t.Fatal(err)
		}
	}
	if in.Writes() != 2 || seen.Load() != 5 {
		t.Fatalf("counted %d writes of %d requests sent, want 2 of 5", in.Writes(), seen.Load())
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
			in := NewInjector([]Fault{{Write: 2, Kind: tc.kind}})
			op := operatorOf(t, in, cfg)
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
			if err := send(t, operatorOf(t, in, cfg), http.MethodGet, path+"/two", "", ""); err != nil {
				t.Fatalf("a new operator: %v", err)
			}
			if f := in.Fired(); len(f) != 1 || f[0] != (Fault{Write: 2, Kind: tc.kind}) {
				t.Fatalf("fired %v", f)
			}
		})
	}
}

// Under the operator's effect log and the barrier's Audit-IDs, as the operator stacks them, a
// lost answer is an indeterminate effect whose AuditID is the attempt's, the ID the injector
// reports for it.
func TestLostAnswerIsAnIndeterminateEffectOfItsAttempt(t *testing.T) {
	cfg, seen := server(t)
	in := NewInjector([]Fault{{Write: 1, Kind: FaultLoseAnswer}})
	op, err := in.Operator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var effects []releaseapply.Effect
	if err := releaseapply.RecordEffects(op, releaseapply.EffectLogFunc(func(e releaseapply.Effect) { effects = append(effects, e) })); err != nil {
		t.Fatal(err)
	}
	barrier.SendAuditIDs(op)
	rt, err := rest.TransportFor(op)
	if err != nil {
		t.Fatal(err)
	}
	ctx := releaseapply.WithRelease(barrier.WithAuditID(context.Background(), "attempt-7"), "release-uid", 3)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Host+"/api/v1/namespaces/env/configmaps", strings.NewReader(`{"metadata":{"name":"web"}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if _, err := rt.RoundTrip(req); !errors.Is(err, ErrAnswerLost) {
		t.Fatalf("the write answered %v", err)
	}
	if seen.Load() != 1 {
		t.Fatalf("%d requests reached the server, want 1", seen.Load())
	}
	if len(effects) != 1 || effects[0].Outcome != releaseapply.OutcomeIndeterminate || effects[0].AuditID != "attempt-7" ||
		effects[0].Attempt != "attempt-7" || effects[0].Revision != 3 || effects[0].Name != "web" {
		t.Fatalf("effects %+v", effects)
	}
	if lost := in.Lost(); len(lost) != 1 || lost[0] != "attempt-7" {
		t.Fatalf("lost %v", lost)
	}
}

// An operator that crashed sends nothing more: its later requests are no effect of the log.
func TestACrashedOperatorWritesNoEffect(t *testing.T) {
	cfg, seen := server(t)
	in := NewInjector([]Fault{{Write: 1, Kind: FaultCrashAfterAnswer}})
	op := operatorOf(t, in, cfg)
	var effects []releaseapply.Effect
	if err := releaseapply.RecordEffects(op, releaseapply.EffectLogFunc(func(e releaseapply.Effect) { effects = append(effects, e) })); err != nil {
		t.Fatal(err)
	}
	if err := send(t, op, http.MethodPost, "/api/v1/namespaces/env/configmaps", "", `{"metadata":{"name":"web"}}`); err != nil {
		t.Fatal(err)
	}
	if err := send(t, op, http.MethodPost, "/api/v1/namespaces/env/configmaps", "", `{"metadata":{"name":"api"}}`); !errors.Is(err, ErrCrashed) {
		t.Fatalf("the write after the crash answered %v", err)
	}
	if seen.Load() != 1 || len(effects) != 1 || effects[0].Name != "web" {
		t.Fatalf("%d requests reached the server, effects %+v", seen.Load(), effects)
	}
}

func TestInjectorGoesUnderEveryOtherWrapper(t *testing.T) {
	cfg, _ := server(t)
	barrier.SendAuditIDs(cfg)
	if _, err := NewInjector(nil).Operator(cfg); err == nil {
		t.Fatal("the injector went over a wrapper")
	}
}
