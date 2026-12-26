// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package openbaorestore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// snapshotArchive is a file shaped like `bao operator raft snapshot save` writes: a gzip
// of a tar holding meta.json, state.bin and their SHA256SUMS. A wrongSum lists another
// hash for state.bin.
func snapshotArchive(t *testing.T, wrongSum bool) []byte {
	t.Helper()
	files := []struct{ name, body string }{
		{"meta.json", `{"Version":1,"ID":"2-18-1766716732000","Index":18,"Term":2}`},
		{"state.bin", strings.Repeat("raft state ", 4096)},
	}
	var sums strings.Builder
	for _, f := range files {
		sum := sha256.Sum256([]byte(f.body))
		if wrongSum && f.name == "state.bin" {
			sum = sha256.Sum256([]byte("something else"))
		}
		fmt.Fprintf(&sums, "%x  %s\n", sum, f.name)
	}
	files = append(files, struct{ name, body string }{"SHA256SUMS", sums.String()})
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestCopyCheckScriptJudgesTheCopy runs the script the scratch server runs on its copy,
// with the local sh, tar and sha256sum, on whole, cut and mislabelled snapshots.
func TestCopyCheckScriptJudgesTheCopy(t *testing.T) {
	whole := snapshotArchive(t, false)
	cases := []struct {
		name      string
		data      []byte
		sumsMatch bool
	}{
		{"whole", whole, true},
		{"cut inside state.bin", whole[:len(whole)/2], false},
		{"sums that list another hash", snapshotArchive(t, true), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "drill.snap")
			if err := os.WriteFile(path, c.data, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := run(context.Background(), nil, "sh", "-c", copyCheckScript, "sh", path)
			if err != nil {
				t.Fatalf("the check script: %v", err)
			}
			got, err := parseCopyCheck(out)
			if err != nil {
				t.Fatalf("parseCopyCheck(%q): %v", out, err)
			}
			if got.Bytes != int64(len(c.data)) || got.SumsMatch != c.sumsMatch {
				t.Errorf("check = %+v, want %d bytes and sums matching %v; output:\n%s", got, len(c.data), c.sumsMatch, out)
			}
		})
	}
}

func TestParseCopyCheck(t *testing.T) {
	got, err := parseCopyCheck("bytes=48179\nmeta.json: OK\nstate.bin: OK\nsums=ok")
	if err != nil || got.Bytes != 48179 || !got.SumsMatch {
		t.Errorf("parseCopyCheck(matching) = %+v, %v", got, err)
	}
	got, err = parseCopyCheck("bytes=   24000\ntar: short read\nsums=failed")
	if err != nil || got.Bytes != 24000 || got.SumsMatch || !strings.Contains(got.Detail, "tar: short read") {
		t.Errorf("parseCopyCheck(cut) = %+v, %v", got, err)
	}
	for _, out := range []string{"sums=ok", "bytes=12", "bytes=twelve\nsums=ok", "bytes=12\nsums=maybe"} {
		if _, err := parseCopyCheck(out); err == nil {
			t.Errorf("parseCopyCheck(%q) took an incomplete answer", out)
		}
	}
}
