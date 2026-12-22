// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// multipartObjects is a directory store whose writes go through a multipart
// upload, as S3 does for a large object: the upload is pending from its start
// until it completes, an abort drops it, and completing an aborted upload
// fails (NoSuchUpload) and stores nothing. initiated is the storage's clock for
// every upload, set far in the past: the age a reconciler reads never settles
// whether an upload is abandoned.
type multipartObjects struct {
	*dirObjects
	initiated time.Time
	mu        sync.Mutex
	pending   map[string]bool
	aborted   []string
}

func (m *multipartObjects) begin(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending[key] = true
}

// complete finishes the upload of key, or fails when it was aborted.
func (m *multipartObjects) complete(ctx context.Context, key string) error {
	m.mu.Lock()
	open := m.pending[key]
	delete(m.pending, key)
	m.mu.Unlock()
	if !open {
		return errors.New("NoSuchUpload: the multipart upload was aborted")
	}
	return m.Upload(ctx, journeyBucket, key, strings.NewReader(consistencyBytes))
}

func (m *multipartObjects) AbortUploads(_ context.Context, _ string, startedBefore time.Time, match func(string) bool) (int, error) {
	m.mu.Lock()
	keys := make([]string, 0, len(m.pending))
	for k := range m.pending {
		keys = append(keys, k)
	}
	m.mu.Unlock()
	sort.Strings(keys)
	n := 0
	for _, k := range keys {
		if !m.initiated.Before(startedBefore) || !match(k) {
			continue
		}
		m.mu.Lock()
		if m.pending[k] {
			delete(m.pending, k)
			m.aborted = append(m.aborted, k)
			n++
		}
		m.mu.Unlock()
	}
	return n, nil
}

func (m *multipartObjects) state() (pending, aborted []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.pending {
		pending = append(pending, k)
	}
	return pending, append([]string(nil), m.aborted...)
}

// multipartStore starts a multipart upload of the key, waits at the gate as a
// slow upload does, then completes it.
func multipartStore(m *multipartObjects, g *gate) func(context.Context, string) error {
	return func(ctx context.Context, key string) error {
		m.begin(key)
		g.pass()
		return m.complete(ctx, key)
	}
}

// A publish still uploading has a multipart upload the storage dates far in
// the past. A reconciler run while the publish is in flight in the database
// keeps it, however old it looks; the publish then completes and resolves.
func TestAMultipartUploadOfAPublishInFlightIsKeptWithTheDatabaseAndTheStorage(t *testing.T) {
	f := newConsistencyFixture(t, "src-multipart-live")
	ctx := context.Background()
	m := &multipartObjects{dirObjects: f.objects, initiated: time.Now().Add(-48 * time.Hour), pending: map[string]bool{}}
	digest := strings.Repeat("a1", 32)
	ref := sourcearchive.UploadRef(digest)
	writer, reconciler := f.session(t), f.session(t)
	g := newGate(t)
	published := make(chan error, 1)
	go func() {
		published <- writer.sources.Publish(ctx, f.tenant, ref, f.record(digest), multipartStore(m, g))
	}()
	g.awaitReached(t)

	if _, err := f.reconcilerAt(reconciler.sources, m, time.Now()).RunOnce(ctx); err != nil {
		t.Fatalf("reconciler: %v", err)
	}
	if pending, aborted := m.state(); len(aborted) != 0 || len(pending) != 1 {
		t.Fatalf("pending %v, aborted %v: the upload of a publish in flight was aborted", pending, aborted)
	}
	g.open()
	if err := <-published; err != nil {
		t.Fatalf("the publish = %v", err)
	}
	f.resolvesIntact(t, ref)
}

// The publish loses its database connection while its upload still runs. The
// attempt is still in flight in the database until the reconciler's window
// passes: a run before that keeps the upload. Past the window the reconciler
// drops the attempt and aborts the upload, the upload then fails to complete,
// and nothing is stored, reserved or resolvable.
func TestAMultipartUploadOfAPublishThatLostItsConnectionIsAbortedOnlyPastItsWindow(t *testing.T) {
	f := newConsistencyFixture(t, "src-multipart-lost")
	ctx := context.Background()
	m := &multipartObjects{dirObjects: f.objects, initiated: time.Now().Add(-48 * time.Hour), pending: map[string]bool{}}
	digest := strings.Repeat("b2", 32)
	ref := sourcearchive.UploadRef(digest)
	writer := f.session(t)
	g := newGate(t)
	published := make(chan error, 1)
	go func() {
		published <- writer.sources.Publish(ctx, f.tenant, ref, f.record(digest), multipartStore(m, g))
	}()
	g.awaitReached(t)
	f.terminate(t, writer)

	if _, err := f.reconcilerAt(f.sources, m, time.Now()).RunOnce(ctx); err != nil {
		t.Fatalf("reconciler within the window: %v", err)
	}
	if pending, aborted := m.state(); len(aborted) != 0 || len(pending) != 1 {
		t.Fatalf("pending %v, aborted %v: an upload still accounted for was aborted", pending, aborted)
	}
	if _, err := f.reconcilerAt(f.sources, m, time.Now().Add(3*time.Hour)).RunOnce(ctx); err != nil {
		t.Fatalf("reconciler past the window: %v", err)
	}
	if pending, aborted := m.state(); len(pending) != 0 || len(aborted) != 1 {
		t.Fatalf("pending %v, aborted %v: want the abandoned upload aborted", pending, aborted)
	}
	g.open()
	if err := <-published; err == nil {
		t.Fatal("a publish that lost its connection and its upload reported success")
	}
	if left := f.tenantObjects(t); len(left) != 0 {
		t.Fatalf("stored objects %v, want none", left)
	}
	if _, err := f.sources.Lookup(ctx, f.tenant, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("the reference of the abandoned publish resolves: %v", err)
	}
	var reserved int
	if err := f.db.QueryRow(ctx, `SELECT count(*) FROM source_publications WHERE tenant_id = $1`, f.tenant).Scan(&reserved); err != nil || reserved != 0 {
		t.Fatalf("publications left = %d, %v", reserved, err)
	}
}
