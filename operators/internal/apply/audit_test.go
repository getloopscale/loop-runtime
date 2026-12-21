// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package apply

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Codex counterexample 2 on #1074: client-go sends a request again after a 429 (or a 5xx)
// with Retry-After, under the same Audit-ID. The first answer, a 429, then reads as the end
// of the operation while the second attempt may be admitted. An operation sends one request:
// the answer reaches the caller as an error, and the operation stays for Resolve.
func TestOperationSendsOneRequestWhateverTheAnswer(t *testing.T) {
	var mu sync.Mutex
	posts := 0
	var ids []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		posts++
		n := posts
		ids = append(ids, r.Header.Get("Audit-ID"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"TooManyRequests","code":429}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"web","namespace":"env"}}`))
	}))
	defer srv.Close()

	cfg := &rest.Config{Host: srv.URL}
	SendAuditIDs(cfg)
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "env"}}
	_, err = cs.CoreV1().ConfigMaps("env").Create(WithAuditID(context.Background(), "op-1"), cm, metav1.CreateOptions{})
	if !apierrors.IsTooManyRequests(err) {
		t.Errorf("err = %v, want the 429 the API server sent", err)
	}
	if posts != 1 {
		t.Errorf("the API server received %d requests for one operation (Audit-IDs %v), want 1", posts, ids)
	}

	// Without an operation, client-go keeps its retries.
	posts = 0
	if _, err := cs.CoreV1().ConfigMaps("env").Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
		t.Errorf("a request outside any operation: %v", err)
	}
	if posts != 2 {
		t.Errorf("a request outside any operation reached the server %d times, want 2 (client-go's retry)", posts)
	}
}

// A second round trip under one operation (an exec credential plugin retrying after a 401)
// is refused before it is sent.
func TestSecondAttemptOfAnOperationIsNeverSent(t *testing.T) {
	sent := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sent++ }))
	defer srv.Close()
	rt := auditIDTransport{next: http.DefaultTransport}
	ctx := WithAuditID(context.Background(), "op-2")
	for i := 0; i < 2; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := rt.RoundTrip(req)
		if i == 0 {
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			continue
		}
		if !errors.Is(err, ErrSecondAttempt) {
			t.Errorf("second attempt: err = %v, want ErrSecondAttempt", err)
		}
	}
	if sent != 1 {
		t.Errorf("the server received %d requests, want 1", sent)
	}
}
