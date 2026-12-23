// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

func packedArchive(t *testing.T) (string, sourcearchive.Archive) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("package main\n")
	if err := tw.WriteHeader(&tar.Header{Name: "main.go", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	packed, err := sourcearchive.Pack(&buf, 0, archive.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(packed.Close)
	return packed.Path, packed.Archive
}

func TestUnpackWritesTheVerifiedTree(t *testing.T) {
	path, got := packedArchive(t)
	dest := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := run([]string{"--archive", path, "--digest", got.Digest, "--size", strconv.FormatInt(got.Size, 10), "--dest", dest}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dest, "main.go")); err != nil {
		t.Fatalf("main.go not extracted: %v", err)
	}
}

func TestUnpackRefusesAnArchiveThatDoesNotMatch(t *testing.T) {
	path, got := packedArchive(t)
	dest := t.TempDir()
	var stdout, stderr bytes.Buffer

	code := run([]string{"--archive", path, "--digest", strings.Repeat("0", 64), "--size", strconv.FormatInt(got.Size, 10), "--dest", dest}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("exit 0 for an archive whose digest differs")
	}
	if !strings.Contains(stderr.String(), "digest") {
		t.Fatalf("stderr %q does not say the digest differs", stderr.String())
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Fatalf("wrote %d entries before refusing", len(entries))
	}
}

func TestUnpackRefusesMissingArguments(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--archive", "x"}, &stdout, &stderr); code == 0 {
		t.Fatal("exit 0 with no digest, size or destination")
	}
}

// The release of the build templates runs this in the selected runner image
// before it applies them: a runner without a working source-unpack stops the
// release instead of every build.
func TestSelfCheckUnpacksAnArchiveItWrote(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run([]string{"--self-check"}, &stdout, &stderr)

	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "self-check passed") {
		t.Fatalf("stdout %q does not report the check", stdout.String())
	}
}
