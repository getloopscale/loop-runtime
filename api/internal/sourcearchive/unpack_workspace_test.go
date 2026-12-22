// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
		crashed := sourcearchive.PrivateUnpackPrefix(dest) + "123"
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
		if leftovers := privateDirs(t, volume, dest); len(leftovers) != 0 {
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

// privateDirs lists the private unpack directories of dest.
func privateDirs(t *testing.T, _ string, dest string) []string {
	t.Helper()
	prefix := sourcearchive.PrivateUnpackPrefix(dest)
	entries, err := os.ReadDir(filepath.Dir(prefix))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(prefix)) {
			dirs = append(dirs, e.Name())
		}
	}
	return dirs
}

// Each destination has its own lock, so an attempt for one must not touch the
// private directory of an attempt for another destination in the same parent,
// which may still be extracting, whatever the two names: one that extends the
// other's private prefix, or names a glob would read as a pattern. And an
// attempt removes the private directories of its own destination whatever its
// name.
func TestUnpackRemovesOnlyThePrivateDirectoriesOfItsOwnDestination(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	for _, pair := range [][2]string{
		{"source", "other"},
		{"source", "source.source-unpack-other"},
		{"src[1]", "src1"},
		{"s*", "source"},
		{"a?c", "abc"},
	} {
		t.Run(pair[0]+" beside "+pair[1], func(t *testing.T) {
			volume := t.TempDir()
			dest, other := filepath.Join(volume, pair[0]), filepath.Join(volume, pair[1])
			running := sourcearchive.PrivateUnpackPrefix(other) + "7"
			crashed := sourcearchive.PrivateUnpackPrefix(dest) + "9"
			for _, dir := range []string{running, crashed} {
				if err := os.MkdirAll(dir, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "half.go"), []byte("half"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest); err != nil {
				t.Fatal(err)
			}

			if b, err := os.ReadFile(filepath.Join(running, "half.go")); err != nil || string(b) != "half" {
				t.Fatalf("the private directory of %s was touched: %q, %v", pair[1], b, err)
			}
			if leftovers := privateDirs(t, volume, dest); len(leftovers) != 0 {
				t.Fatalf("the private directories of %s were left: %v", pair[0], leftovers)
			}
		})
	}
}

// A published destination is never an attempt's leftover, whatever its name:
// one named like the private directories of another destination, as
// .source-unpack-<sha256 of "source">-other is for source, keeps its tree when
// source is unpacked beside it.
func TestUnpackNeverRemovesAnotherPublishedDestination(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	volume := t.TempDir()
	sum := sha256.Sum256([]byte("source"))
	for _, name := range []string{".source-unpack-" + hex.EncodeToString(sum[:]) + "-other", ".source.source-unpack-other"} {
		if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, filepath.Join(volume, name)); err != nil {
			t.Fatalf("Unpack into %s: %v", name, err)
		}
	}

	if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, filepath.Join(volume, "source")); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{".source-unpack-" + hex.EncodeToString(sum[:]) + "-other", ".source.source-unpack-other"} {
		if b, err := os.ReadFile(filepath.Join(volume, name, "main.go")); err != nil || string(b) != "package main" {
			t.Fatalf("the published tree of %s was removed: %q, %v", name, b, err)
		}
	}
}

// The private directories live in a directory of their own, which no
// destination may be or sit in.
func TestUnpackRefusesADestinationInsideThePrivateSpace(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	volume := t.TempDir()
	private := filepath.Dir(sourcearchive.PrivateUnpackPrefix(filepath.Join(volume, "source")))
	for _, dest := range []string{private, filepath.Join(private, "x")} {
		if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest); err == nil {
			t.Fatalf("Unpack into %s, inside the private space, was accepted", dest)
		}
	}
}

// A relative destination is judged by the path it resolves to: from a working
// directory inside the private space, "<sha256 of source>-other" is a
// destination inside it, refused, and never a tree a later unpack of source
// removes as its leftover.
func TestUnpackRefusesARelativeDestinationThatResolvesInsideThePrivateSpace(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "main.go", body: "package main"}), 0)
	volume := t.TempDir()
	if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, filepath.Join(volume, "seed")); err != nil {
		t.Fatal(err)
	}
	space := filepath.Dir(sourcearchive.PrivateUnpackPrefix(filepath.Join(volume, "source")))
	sum := sha256.Sum256([]byte("source"))
	relative := hex.EncodeToString(sum[:]) + "-other"
	t.Chdir(space)

	_, err := sourcearchive.Unpack(path, got.Digest, got.Size, relative)

	if err == nil {
		if _, err := sourcearchive.Unpack(path, got.Digest, got.Size, filepath.Join(volume, "source")); err != nil {
			t.Fatal(err)
		}
		_, statErr := os.Stat(filepath.Join(space, relative, "main.go"))
		t.Fatalf("Unpack into %s from inside the private space was accepted; after an unpack of source the tree is %v", relative, statErr)
	}
	if !errors.Is(err, sourcearchive.ErrWorkspaceCollision) {
		t.Fatalf("Unpack into %s from inside the private space = %v, want ErrWorkspaceCollision", relative, err)
	}
}
