// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// store points the AWS environment of the command at a fake S3 with a static
// key, the way the secret profile of the build templates does.
func store(t *testing.T) *memoryStore {
	t.Helper()
	f := newMemoryStore()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDBUILD")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "build-secret")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	return f
}

func runCmd(args ...string) (string, string, int) {
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

func TestPutThenGetCopiesTheFileThroughTheStore(t *testing.T) {
	f := store(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "cache.tar.gz")
	if err := os.WriteFile(src, []byte("node_modules archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, stderr, code := runCmd("put", "--bucket", "loop-runtime-build-cache", "--key", "tn/cache/deps/p/node-modules-abc.tar.gz", "--file", src); code != 0 {
		t.Fatalf("put exit %d: %s", code, stderr)
	}
	if got := string(f.objects["/loop-runtime-build-cache/tn/cache/deps/p/node-modules-abc.tar.gz"]); got != "node_modules archive" {
		t.Fatalf("stored object = %q", got)
	}
	for _, a := range f.auth {
		if !strings.Contains(a, "Credential=AKIDBUILD/") {
			t.Fatalf("request not signed with the environment key: %q", a)
		}
	}

	dest := filepath.Join(dir, "restored.tar.gz")
	if _, stderr, code := runCmd("get", "--bucket", "loop-runtime-build-cache", "--key", "tn/cache/deps/p/node-modules-abc.tar.gz", "--file", dest); code != 0 {
		t.Fatalf("get exit %d: %s", code, stderr)
	}
	if got, _ := os.ReadFile(dest); string(got) != "node_modules archive" {
		t.Fatalf("restored file = %q", got)
	}
}

// The clone step fails the build on any error, and the cache restore treats a
// missing object as a miss: the exit code tells them apart.
func TestGetOfAMissingObjectExitsNotFoundAndWritesNothing(t *testing.T) {
	store(t)
	dest := filepath.Join(t.TempDir(), "source.tar.gz")
	_, stderr, code := runCmd("get", "--bucket", "builds", "--key", "tn/source/sha256/d/o.tar.gz", "--file", dest)
	if code != exitNotFound {
		t.Fatalf("exit = %d, want %d: %s", code, exitNotFound, stderr)
	}
	if !strings.Contains(stderr, "builds/tn/source/sha256/d/o.tar.gz") {
		t.Fatalf("stderr does not name the object: %s", stderr)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("a failed get must leave no file, stat err = %v", err)
	}
}

// A missing bucket is a store that is not set up, not a missing object: neither command
// may answer with the cache-miss code, or a restore would build without the cache in
// silence and a save would look like a miss.
func TestAMissingBucketIsAFailureNotAMiss(t *testing.T) {
	store(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)
	dir := t.TempDir()
	src := filepath.Join(dir, "cache.tar.gz")
	if err := os.WriteFile(src, []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"get", "put"} {
		file := src
		if command == "get" {
			file = filepath.Join(dir, "restored.tar.gz")
		}
		_, stderr, code := runCmd(command, "--bucket", "loop-runtime-build-cache", "--key", "tn/cache/deps/k.tar.gz", "--file", file)
		if code != exitFailure {
			t.Errorf("%s exit = %d, want %d: %s", command, code, exitFailure, stderr)
		}
	}
}

func TestAPodWithNoCredentialsFailsNamingTheChain(t *testing.T) {
	store(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	// The role source answers at once that it has nothing, instead of the
	// instance metadata address timing out.
	noRole := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(noRole.Close)
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", noRole.URL)
	src := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCmd("put", "--bucket", "loop-runtime-builds", "--key", "k", "--file", src)
	if code != exitFailure {
		t.Fatalf("exit = %d, want %d", code, exitFailure)
	}
	if !strings.Contains(stderr, "no AWS credentials") {
		t.Fatalf("stderr does not name the credential chain: %s", stderr)
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	for name, args := range map[string][]string{
		"no command":      nil,
		"unknown command": {"mirror"},
		"missing key":     {"get", "--bucket", "b", "--file", "f"},
		"missing file":    {"put", "--bucket", "b", "--key", "k"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, code := runCmd(args...); code != exitUsage {
				t.Fatalf("exit = %d, want %d", code, exitUsage)
			}
		})
	}
}

func TestSelfCheckRoundTripsWithoutTheNetwork(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	stdout, stderr, code := runCmd("--self-check")
	if code != 0 || !strings.Contains(stdout, "self-check passed") {
		t.Fatalf("self-check exit %d: %s %s", code, stdout, stderr)
	}
}
