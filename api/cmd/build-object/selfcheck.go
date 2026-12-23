// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/objectstore"
)

// selfCheck puts a file and gets it back through a store that lives in this
// process, signed with a static key. The release of the build templates runs it
// in the runner image it selected (runner-check-hook.yaml), so a runner without
// this command, or one that cannot write its temporary directory as the build
// user, fails the release before any template calls it.
func selfCheck() error {
	srv := httptest.NewServer(newMemoryStore())
	defer srv.Close()
	store, err := objectstore.NewS3Store(srv.URL, "self-check", "self-check-secret")
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "build-object-self-check-")
	if err != nil {
		return fmt.Errorf("temporary directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	want := []byte("build-object self-check\n")
	src := filepath.Join(dir, "put")
	if err := os.WriteFile(src, want, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", src, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := put(ctx, store, "self-check", "object", src); err != nil {
		return err
	}
	dest := filepath.Join(dir, "get")
	if _, err := get(ctx, store, "self-check", "object", dest); err != nil {
		return err
	}
	// #nosec G304 -- a file this function created in its own temporary directory.
	got, err := os.ReadFile(dest)
	if err != nil {
		return fmt.Errorf("read %s: %w", dest, err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("got %q back, put %q", got, want)
	}
	return nil
}

// memoryStore answers the path-style PUT, GET and HEAD the round trip sends,
// and keeps the authorization header of each request.
type memoryStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	auth    []string
}

func newMemoryStore() *memoryStore { return &memoryStore{objects: map[string][]byte{}} }

func (m *memoryStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.auth = append(m.auth, r.Header.Get("Authorization"))
	switch r.Method {
	case http.MethodPut:
		data, err := readPayload(r)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.objects[r.URL.Path] = data
		w.Header().Set("ETag", `"self-check"`)
	case http.MethodGet, http.MethodHead:
		if r.Method == http.MethodHead && strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 0 {
			// The bucket itself: every bucket exists in memory.
			return
		}
		data, ok := m.objects[r.URL.Path]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			}
			return
		}
		w.Header().Set("ETag", `"self-check"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// readPayload returns the body of a PUT. Over plain HTTP the client signs each
// chunk (aws-chunked: "<hex length>;chunk-signature=<sig>\r\n<data>\r\n", ending
// with a zero-length chunk), so the chunk framing is removed.
func readPayload(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return body, nil
	}
	var data []byte
	for {
		header, rest, ok := bytes.Cut(body, []byte("\r\n"))
		if !ok {
			return nil, fmt.Errorf("aws-chunked body: no chunk header")
		}
		sizeHex, _, _ := bytes.Cut(header, []byte(";"))
		size, err := strconv.ParseInt(string(sizeHex), 16, 64)
		if err != nil || size < 0 || int64(len(rest)) < size+2 {
			return nil, fmt.Errorf("aws-chunked body: bad chunk %q", header)
		}
		if size == 0 {
			return data, nil
		}
		data = append(data, rest[:size]...)
		body = rest[size+2:]
	}
}
