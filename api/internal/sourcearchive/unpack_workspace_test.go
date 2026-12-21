// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// The build sees the archive's files and nothing in their place: an entry the
// workspace already holds is refused, not overwritten. An unrelated entry, such
// as the lost+found of a fresh volume, stays.
func TestUnpackNeverOverwritesWhatTheWorkspaceHolds(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	dest := t.TempDir()
	planted := filepath.Join(dest, "main.go")
	if err := os.WriteFile(planted, []byte("planted"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest); err == nil {
		t.Fatal("an archive was unpacked over a file already in the workspace")
	}
	if b, _ := os.ReadFile(planted); string(b) != "planted" {
		t.Fatalf("the file in the workspace was overwritten with %q", b)
	}
}

func TestUnpackKeepsAnUnrelatedEntryOfTheWorkspace(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	dest := t.TempDir()
	if err := os.Mkdir(filepath.Join(dest, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest); err != nil {
		t.Fatalf("Unpack beside lost+found: %v", err)
	}
	entries, _ := os.ReadDir(dest)
	if len(entries) != 2 {
		t.Fatalf("workspace holds %d entries, want main.go and lost+found", len(entries))
	}
}

// An archive whose digest verifies but whose entries do not pass the safe
// extractor leaves the workspace as empty as it found it, even when entries
// before the refused one were valid.
func TestARefusedUnpackLeavesTheWorkspaceEmpty(t *testing.T) {
	raw := tarGz(t, entry{name: "a.txt", body: "a"}, entry{name: "../escape", body: "x"})
	path := filepath.Join(t.TempDir(), "half.tar.gz")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, size := sha(t, path)
	dest := t.TempDir()

	if _, err := sourcearchive.Unpack(path, digest, size, dest); err == nil {
		t.Fatal("an archive with an escaping entry was unpacked")
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Fatalf("the refused archive left %d entries in the workspace", len(entries))
	}
}
