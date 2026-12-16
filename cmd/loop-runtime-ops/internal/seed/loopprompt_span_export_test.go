// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package seed

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeLooptraceKeys stands in for looptrace's key admin API: the bootstrap token mints,
// lists the default workspace and revokes; a minted key stays listed until revoked.
type fakeLooptraceKeys struct {
	mu        sync.Mutex
	bootstrap string
	active    map[string]bool // key id -> active
	mintedFor []map[string]any
	revoked   []string
	counter   int
}

func (f *fakeLooptraceKeys) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+f.bootstrap {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/admin/keys":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mintedFor = append(f.mintedFor, body)
		f.counter++
		id := "apk-" + strconv.Itoa(f.counter)
		f.active[id] = true
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "secret": "looptrace_live_mint-" + strconv.Itoa(f.counter)})
	case r.Method == http.MethodGet && r.URL.Path == "/v1/admin/keys":
		keys := []map[string]any{}
		for id, ok := range f.active {
			if ok {
				keys = append(keys, map[string]any{"id": id})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/admin/keys/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/admin/keys/")
		f.revoked = append(f.revoked, id)
		if !f.active[id] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.active[id] = false
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

type spanExportFixture struct {
	t      *testing.T
	client ctrlclient.Client
	trace  *fakeLooptraceKeys
	server *httptest.Server
}

func newSpanExportFixture(t *testing.T, extra ...ctrlclient.Object) *spanExportFixture {
	t.Helper()
	f := &spanExportFixture{t: t, trace: &fakeLooptraceKeys{bootstrap: "boot-looptrace", active: map[string]bool{}}}
	f.server = httptest.NewServer(f.trace)
	t.Cleanup(f.server.Close)
	objs := []ctrlclient.Object{
		readyDeployment(dataPlaneNamespace, "looptrace"),
		readyDeployment(dataPlaneNamespace, "loopprompt"),
		bootstrapSecret("looptrace", f.trace.bootstrap),
	}
	f.client = fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(append(objs, extra...)...).Build()
	return f
}

func (f *spanExportFixture) deps() Deps {
	return Deps{
		Ctx:                  context.Background(),
		Kube:                 NewKubeClient(f.client),
		CtrlClient:           f.client,
		RolloutSettleTimeout: 50 * time.Millisecond,
		PortForwardCtor: func(_ context.Context, target TunnelTarget) (*Tunnel, error) {
			if target.PodLabels["app.kubernetes.io/name"] != "looptrace" {
				return nil, errors.New("no pod for " + target.PodLabels["app.kubernetes.io/name"])
			}
			u, _ := url.Parse(f.server.URL)
			port, _ := strconv.Atoi(u.Port())
			return &Tunnel{LocalPort: port, Close: func() {}}, nil
		},
	}
}

func (f *spanExportFixture) secret() map[string][]byte {
	f.t.Helper()
	var s corev1.Secret
	if err := f.client.Get(context.Background(), fakeKey(dataPlaneNamespace, loopPromptSpanExportSecret), &s); err != nil {
		return nil
	}
	return s.Data
}

func (f *spanExportFixture) promptAnnotation() string {
	f.t.Helper()
	var d appsv1.Deployment
	if err := f.client.Get(context.Background(), fakeKey(dataPlaneNamespace, "loopprompt"), &d); err != nil {
		f.t.Fatalf("get loopprompt: %v", err)
	}
	return d.Spec.Template.Annotations[loopPromptSpanExportAnnotation]
}

func TestLoopPromptSpanExportMintsAMintWriteKeyAndStoresItWithTheEndpoint(t *testing.T) {
	f := newSpanExportFixture(t)

	got := NewLoopPromptSpanExportSeed().Run(f.deps())

	if got.Verdict != PASS {
		t.Fatalf("Run = %v: %s", got.Verdict, got.Reason)
	}
	if len(f.trace.mintedFor) != 1 {
		t.Fatalf("mints = %d, want 1", len(f.trace.mintedFor))
	}
	scopes, _ := f.trace.mintedFor[0]["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "observability:mint-write" {
		t.Fatalf("minted scopes = %v, want exactly observability:mint-write", scopes)
	}
	data := f.secret()
	if string(data["mint-key"]) != "looptrace_live_mint-1" || string(data["mint-key-id"]) != "apk-1" {
		t.Fatalf("stored key = %q id = %q", data["mint-key"], data["mint-key-id"])
	}
	wantEndpoint := "http://looptrace.loop-runtime-data-plane.svc.cluster.local:4318/v1/traces"
	if string(data["otlp-endpoint"]) != wantEndpoint {
		t.Fatalf("stored endpoint = %q, want %q", data["otlp-endpoint"], wantEndpoint)
	}
	if f.promptAnnotation() == "" {
		t.Fatal("loopprompt was not rolled onto the stored key")
	}
	if v := NewLoopPromptSpanExportSeed().Verify(f.deps()); v.Verdict != PASS {
		t.Fatalf("Verify after Run = %v: %s", v.Verdict, v.Reason)
	}
}

func TestLoopPromptSpanExportKeepsAKeyLooptraceStillLists(t *testing.T) {
	f := newSpanExportFixture(t)
	if got := NewLoopPromptSpanExportSeed().Run(f.deps()); got.Verdict != PASS {
		t.Fatalf("first Run = %v: %s", got.Verdict, got.Reason)
	}
	rolled := f.promptAnnotation()

	got := NewLoopPromptSpanExportSeed().Run(f.deps())

	if got.Verdict != PASS {
		t.Fatalf("second Run = %v: %s", got.Verdict, got.Reason)
	}
	if len(f.trace.mintedFor) != 1 {
		t.Fatalf("mints = %d, want 1: a listed key must be kept", len(f.trace.mintedFor))
	}
	if f.promptAnnotation() != rolled {
		t.Fatal("loopprompt was rolled again although its key did not change")
	}
}

func TestLoopPromptSpanExportReplacesAKeyLooptraceNoLongerLists(t *testing.T) {
	stale := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: dataPlaneNamespace, Name: loopPromptSpanExportSecret},
		Data: map[string][]byte{
			"mint-key": []byte("looptrace_live_gone"), "mint-key-id": []byte("apk-gone"),
			"otlp-endpoint": []byte("http://looptrace.loop-runtime-data-plane.svc.cluster.local:4318/v1/traces"),
		},
	}
	f := newSpanExportFixture(t, stale)

	got := NewLoopPromptSpanExportSeed().Run(f.deps())

	if got.Verdict != PASS {
		t.Fatalf("Run = %v: %s", got.Verdict, got.Reason)
	}
	if string(f.secret()["mint-key"]) != "looptrace_live_mint-1" {
		t.Fatalf("stored key = %q, want the new one", f.secret()["mint-key"])
	}
	if len(f.trace.revoked) != 1 || f.trace.revoked[0] != "apk-gone" {
		t.Fatalf("revoked = %v, want the stale id revoked before minting", f.trace.revoked)
	}
}

func TestLoopPromptSpanExportVerifyFailsWhenTheKeyWasRevoked(t *testing.T) {
	f := newSpanExportFixture(t)
	if got := NewLoopPromptSpanExportSeed().Run(f.deps()); got.Verdict != PASS {
		t.Fatalf("Run = %v: %s", got.Verdict, got.Reason)
	}
	f.trace.active["apk-1"] = false

	if v := NewLoopPromptSpanExportSeed().Verify(f.deps()); v.Verdict != FAIL {
		t.Fatalf("Verify = %v, want FAIL for a revoked key", v.Verdict)
	}
}

func TestLoopPromptSpanExportSkipsWithoutLooptraceOrLoopprompt(t *testing.T) {
	client := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(readyDeployment(dataPlaneNamespace, "loopprompt")).Build()
	d := Deps{Ctx: context.Background(), Kube: NewKubeClient(client), CtrlClient: client}

	if got := NewLoopPromptSpanExportSeed().Run(d); got.Verdict != SKIP {
		t.Fatalf("Run = %v, want SKIP when looptrace is not deployed", got.Verdict)
	}
}
