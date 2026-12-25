// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// pausingReader stops before the read that would go past after bytes, tells
// reached once, and goes on when release is closed.
type pausingReader struct {
	r       io.Reader
	after   int
	read    int
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (p *pausingReader) Read(b []byte) (int, error) {
	if p.read >= p.after {
		p.once.Do(func() { close(p.reached) })
		<-p.release
	}
	n, err := p.r.Read(b)
	p.read += n
	return n, err
}

// Two attempts of the clone step can run on the same volume at once (a retry
// while the first pod still runs). The second must not touch the extraction
// of the first: here the first has written a/one.txt and is still extracting
// b/big.bin when the second starts and then stops before publishing. Unguarded,
// the second clears the first's unpack dir, the first recreates it for
// c/three.txt and publishes a tree without a/one.txt. The tree published at
// dest must be the whole archive.
func TestAConcurrentAttemptNeverPublishesATreeMissingAFile(t *testing.T) {
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	path, got := pack(t, tarGz(t,
		entry{name: "a/one.txt", body: "first"},
		entry{name: "b/big.bin", body: string(big)},
		entry{name: "c/three.txt", body: "third"},
	), 0)
	dest := filepath.Join(t.TempDir(), "source")

	first := &pausingReader{after: 256 << 10, reached: make(chan struct{}), release: make(chan struct{})}
	second := &pausingReader{after: 0, reached: make(chan struct{}), release: make(chan struct{})}
	var mu sync.Mutex
	calls := 0
	defer sourcearchive.SetExtractReader(func(r io.Reader) io.Reader {
		mu.Lock()
		defer mu.Unlock()
		calls++
		p := first
		if calls > 1 {
			p = second
		}
		p.r = r
		return p
	})()

	waiting := make(chan struct{})
	var waitOnce sync.Once
	defer sourcearchive.SetLockWait(func() { waitOnce.Do(func() { close(waiting) }) })()

	errs := make(chan error, 2)
	go func() {
		_, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest)
		errs <- err
	}()
	<-first.reached
	go func() {
		_, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest)
		errs <- err
	}()
	// The second attempt either finds the lock held and waits for the first,
	// or, unguarded, clears the unpack dirs and stops at its own extraction.
	// Each is a point the second reaches; no clock decides which one it was.
	select {
	case <-waiting:
	case <-second.reached:
	}
	close(first.release)
	firstErr := <-errs
	close(second.release)
	secondErr := <-errs

	one, err := os.ReadFile(filepath.Join(dest, "a", "one.txt"))
	if err != nil || string(one) != "first" {
		t.Fatalf("the published tree lost a/one.txt: %q, %v", one, err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "b", "big.bin")); err != nil || len(b) != len(big) {
		t.Fatalf("the published tree lost b/big.bin: %d bytes, %v", len(b), err)
	}
	if firstErr != nil || secondErr != nil {
		t.Fatalf("an attempt failed: %v, %v", firstErr, secondErr)
	}
}
