// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package seed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeBucketStore answers the bucket HEAD and PUT an S3 client sends, path-style,
// and records the authorization header so the test can prove requests are signed.
type fakeBucketStore struct {
	mu      sync.Mutex
	buckets map[string]bool
	created []string
	auth    []string
}

func (f *fakeBucketStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	bucket := strings.Trim(r.URL.Path, "/")
	switch r.Method {
	case http.MethodHead:
		if !f.buckets[bucket] {
			w.WriteHeader(http.StatusNotFound)
		}
	case http.MethodPut:
		f.buckets[bucket] = true
		f.created = append(f.created, bucket)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func bucketSeedDeps(env map[string]string) Deps {
	return Deps{Ctx: context.Background(), Host: Host{Getenv: func(k string) string { return env[k] }}}
}

func storeEnv(url string) map[string]string {
	return map[string]string{
		"LOOP_RUNTIME_S3_ENDPOINT":   url,
		"LOOP_RUNTIME_S3_ACCESS_KEY": "AKIDLOCAL",
		"LOOP_RUNTIME_S3_SECRET_KEY": "local-secret",
	}
}

func TestObjectStoreBucketsCreatesOnlyTheMissingBuckets(t *testing.T) {
	f := &fakeBucketStore{buckets: map[string]bool{"loop-runtime-builds": true}}
	srv := httptest.NewServer(f)
	defer srv.Close()

	res := NewObjectStoreBucketsSeed().Run(bucketSeedDeps(storeEnv(srv.URL)))
	if res.Verdict != PASS {
		t.Fatalf("Run = %v: %s", res.Verdict, res.Reason)
	}
	if len(f.created) != len(PlatformBuckets)-1 {
		t.Fatalf("created %v, want every platform bucket but the existing one", f.created)
	}
	for _, b := range PlatformBuckets {
		if !f.buckets[b] {
			t.Errorf("bucket %s missing after Run", b)
		}
	}
	for _, a := range f.auth {
		if !strings.Contains(a, "Credential=AKIDLOCAL/") {
			t.Fatalf("request not signed with the configured key: %q", a)
		}
	}

	// A second run converges with nothing to create.
	f.created = nil
	if res := NewObjectStoreBucketsSeed().Run(bucketSeedDeps(storeEnv(srv.URL))); res.Verdict != PASS || len(f.created) != 0 {
		t.Fatalf("second Run = %v (%s), created %v", res.Verdict, res.Reason, f.created)
	}
	if res := NewObjectStoreBucketsSeed().Verify(bucketSeedDeps(storeEnv(srv.URL))); res.Verdict != PASS {
		t.Fatalf("Verify = %v: %s", res.Verdict, res.Reason)
	}
}

func TestObjectStoreBucketsVerifyNamesTheMissingBucket(t *testing.T) {
	f := &fakeBucketStore{buckets: map[string]bool{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	res := NewObjectStoreBucketsSeed().Verify(bucketSeedDeps(storeEnv(srv.URL)))
	if res.Verdict != FAIL || !strings.Contains(res.Reason, "loop-runtime-builds") {
		t.Fatalf("Verify = %v (%s), want FAIL naming the bucket", res.Verdict, res.Reason)
	}
}

// The platform runs no object store of its own: a missing endpoint or key is an
// error the operator must fix, never a skipped step.
func TestObjectStoreBucketsFailsWithoutTheExternalStore(t *testing.T) {
	for _, missing := range []string{"LOOP_RUNTIME_S3_ENDPOINT", "LOOP_RUNTIME_S3_ACCESS_KEY", "LOOP_RUNTIME_S3_SECRET_KEY"} {
		env := storeEnv("http://127.0.0.1:1")
		delete(env, missing)
		res := NewObjectStoreBucketsSeed().Run(bucketSeedDeps(env))
		if res.Verdict != FAIL || !strings.Contains(res.Reason, missing) {
			t.Errorf("without %s: Run = %v (%s), want FAIL naming it", missing, res.Verdict, res.Reason)
		}
	}
}

func TestObjectStoreBucketsDryRunTouchesNothing(t *testing.T) {
	d := bucketSeedDeps(map[string]string{})
	d.DryRun = true
	if res := NewObjectStoreBucketsSeed().Run(d); res.Verdict != PASS {
		t.Fatalf("dry-run Run = %v: %s", res.Verdict, res.Reason)
	}
}
