// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"errors"
	"io/fs"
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

// The source is published into its own directory of the volume; the volume's
// other entries, such as the lost+found of a fresh volume, stay beside it.
func TestUnpackKeepsAnUnrelatedEntryOfTheVolume(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	volume := t.TempDir()
	if err := os.Mkdir(filepath.Join(volume, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(volume, "source")

	if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest); err != nil {
		t.Fatalf("Unpack beside lost+found: %v", err)
	}
	if _, err := os.Stat(filepath.Join(volume, "lost+found")); err != nil {
		t.Fatalf("lost+found is gone: %v", err)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 1 {
		t.Fatalf("the source directory holds %d entries, want main.go", len(entries))
	}
}

// The tree appears whole or not at all: it is extracted beside the source
// directory and published by one rename. A step that crashed before the
// rename left only a private directory, which the next attempt removes; a
// step that crashed after it left the published tree, which the next attempt
// recognizes and keeps without extracting again.
func TestUnpackPublishesTheTreeByOneRenameAndResumesAfterACrash(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}, entry{name: "lib/a.go", body: "package lib"}), 0)
	volume := t.TempDir()
	dest := filepath.Join(volume, "source")

	t.Run("a crash before the rename", func(t *testing.T) {
		crashed := filepath.Join(volume, ".source.source-unpack-123")
		if err := os.MkdirAll(filepath.Join(crashed, "lib"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(crashed, "main.go"), []byte("half"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the source directory exists before any publication: %v", err)
		}

		files, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest)

		if err != nil || files != 2 {
			t.Fatalf("Unpack after a crash before the rename = %d, %v", files, err)
		}
		if b, _ := os.ReadFile(filepath.Join(dest, "main.go")); string(b) != "package main" {
			t.Fatalf("main.go = %q", b)
		}
		if leftovers, _ := filepath.Glob(filepath.Join(volume, ".source.source-unpack-*")); len(leftovers) != 0 {
			t.Fatalf("private directories left on the volume: %v", leftovers)
		}
	})

	t.Run("a crash after the rename", func(t *testing.T) {
		files, err := sourcearchive.Unpack(filepath.Join(volume, "no-such-download.tar.gz"), got.Digest, got.Size, dest)

		if err != nil || files != 2 {
			t.Fatalf("Unpack of a tree already published = %d, %v; want it kept", files, err)
		}
		if b, _ := os.ReadFile(filepath.Join(dest, "lib", "a.go")); string(b) != "package lib" {
			t.Fatalf("lib/a.go = %q", b)
		}
	})

	t.Run("another archive over the published tree", func(t *testing.T) {
		otherPath, other := pack(t, tarGz(t, entry{name: "other.go", body: "package other"}), 0)

		if _, err := sourcearchive.Unpack(otherPath, other.Digest, other.Size, dest); !errors.Is(err, sourcearchive.ErrWorkspaceCollision) {
			t.Fatalf("Unpack of another archive over a published tree = %v, want ErrWorkspaceCollision", err)
		}
		if _, err := os.Stat(filepath.Join(dest, "other.go")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("the published tree was changed")
		}
	})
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

// Each destination has its own lock, so an attempt for one must not touch the
// private directory of an attempt for another destination in the same parent,
// which may still be extracting.
func TestUnpackRemovesOnlyThePrivateDirectoriesOfItsOwnDestination(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	volume := t.TempDir()
	other := filepath.Join(volume, ".other.source-unpack-7")
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "half.go"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, filepath.Join(volume, "source")); err != nil {
		t.Fatal(err)
	}

	if b, err := os.ReadFile(filepath.Join(other, "half.go")); err != nil || string(b) != "half" {
		t.Fatalf("the private directory of another destination was touched: %q, %v", b, err)
	}
}
