// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

type entry struct {
	name     string
	body     string
	typeflag byte
	linkname string
	mode     int64
}

func tarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typeflag := e.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{Name: e.name, Typeflag: typeflag, Linkname: e.linkname, Mode: mode, Size: int64(len(e.body))}
		if typeflag != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func pack(t *testing.T, raw []byte, strip int) (string, sourcearchive.Archive) {
	t.Helper()
	packed, err := sourcearchive.Pack(bytes.NewReader(raw), strip, archive.Limits{})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	t.Cleanup(packed.Close)
	return packed.Path, packed.Archive
}

func sha(t *testing.T, path string) (string, int64) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), int64(len(data))
}

// The archive a build receives is named by the digest of its bytes, so the same
// tree packed twice, from an upload or from a GitHub tarball with its top
// directory, must give the same digest whatever order and metadata it came with.
func TestPackGivesOneDigestPerTree(t *testing.T) {
	upload := tarGz(t,
		entry{name: "b.txt", body: "b"},
		entry{name: "src/", typeflag: tar.TypeDir, mode: 0o700},
		entry{name: "src/run.sh", body: "echo", mode: 0o700},
		entry{name: "a.txt", body: "a"},
	)
	github := tarGz(t,
		entry{name: "owner-repo-abc/", typeflag: tar.TypeDir},
		entry{name: "owner-repo-abc/a.txt", body: "a", mode: 0o664},
		entry{name: "owner-repo-abc/src/run.sh", body: "echo", mode: 0o775},
		entry{name: "owner-repo-abc/b.txt", body: "b"},
	)
	uploadPath, fromUpload := pack(t, upload, 0)
	_, fromGitHub := pack(t, github, 1)

	if fromUpload != fromGitHub {
		t.Fatalf("one tree, two archives: upload %+v, github %+v", fromUpload, fromGitHub)
	}
	digest, size := sha(t, uploadPath)
	if fromUpload.Digest != digest || fromUpload.Size != size {
		t.Fatalf("Pack reported %+v, the file is %s (%d bytes)", fromUpload, digest, size)
	}
}

// The CLI names every entry ./<path>, since tar reads a name that starts with @
// as another archive. Such an upload is the same tree as one without the
// prefix, and an npm scope keeps its @.
func TestPackReadsEntriesNamedFromTheCurrentDirectory(t *testing.T) {
	dotted := tarGz(t,
		entry{name: "./@scope/pkg/index.js", body: "scoped"},
		entry{name: "./server.js", body: "app"},
	)
	plain := tarGz(t,
		entry{name: "@scope/pkg/index.js", body: "scoped"},
		entry{name: "server.js", body: "app"},
	)
	_, fromDotted := pack(t, dotted, 0)
	_, fromPlain := pack(t, plain, 0)
	if fromDotted != fromPlain {
		t.Fatalf("./ named entries packed to %+v, plain ones to %+v", fromDotted, fromPlain)
	}
}

// The canonical archive names every directory the tree has, also those the
// upload only implied by a file's path, and the runner counts them against the
// same entry budget. Pack refuses a tree whose canonical archive is over it,
// before any reference names it, rather than publish one the runner refuses.
func TestPackRefusesATreeWhoseCanonicalArchiveIsOverTheEntryBudget(t *testing.T) {
	upload := tarGz(t, entry{name: "a/b/c/run.js", body: "deep"})
	_, err := sourcearchive.Pack(bytes.NewReader(upload), 0, archive.Limits{Entries: 3})
	if !errors.Is(err, archive.ErrFileCountLimit) || !sourcearchive.Refused(err) {
		t.Fatalf("Pack of one file under three implied directories with 3 entries allowed = %v; want a refusal over the entry limit", err)
	}
	packed, err := sourcearchive.Pack(bytes.NewReader(upload), 0, archive.Limits{Entries: 4})
	if err != nil {
		t.Fatalf("Pack with room for the canonical entries: %v", err)
	}
	t.Cleanup(packed.Close)
	if _, err := sourcearchive.Unpack(packed.Path, packed.Digest, packed.Size, t.TempDir()); err != nil {
		t.Fatalf("the runner refused what Pack published: %v", err)
	}
}

func TestPackRefusesUnsafeEntries(t *testing.T) {
	cases := map[string][]byte{
		"parent path":   tarGz(t, entry{name: "../escape", body: "x"}),
		"absolute path": tarGz(t, entry{name: "/etc/passwd", body: "x"}),
		"symlink":       tarGz(t, entry{name: "link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}),
		"hardlink":      tarGz(t, entry{name: "link", typeflag: tar.TypeLink, linkname: "a"}),
		"not gzip":      []byte("# v2 git bundle\n"),
		"truncated":     tarGz(t, entry{name: "main.go", body: strings.Repeat("package main\n", 512)})[:64],
		"fifo":          tarGz(t, entry{name: "pipe", typeflag: tar.TypeFifo}),
		"bad trailer":   badGzipTrailer(t),
		"past a limit":  tarGz(t, entry{name: "a", body: "a"}, entry{name: "b", body: "b"}, entry{name: "c", body: "c"}),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			packed, err := sourcearchive.Pack(bytes.NewReader(raw), 0, archive.Limits{Entries: 2})
			if err == nil {
				packed.Close()
				t.Fatal("Pack accepted an unsafe archive")
			}
			// The caller sent it, so the caller is told: this is not a fault
			// of the platform.
			if !sourcearchive.Refused(err) {
				t.Fatalf("Refused(%v) = false, want true", err)
			}
		})
	}
}

// badGzipTrailer is a valid archive whose gzip checksum is wrong: every tar
// entry reads, and only the end of the stream tells the bytes apart.
func badGzipTrailer(t *testing.T) []byte {
	t.Helper()
	raw := tarGz(t, entry{name: "main.go", body: "package main"})
	raw[len(raw)-8] ^= 0xff
	return raw
}

// A fault of the platform, such as a full disk or a failed upload, is not the
// caller's archive being refused.
func TestRefusedIsOnlyAboutTheArchive(t *testing.T) {
	if !sourcearchive.Refused(sourcearchive.ErrEmptySource) {
		t.Error("an empty tree is refused")
	}
	for _, err := range []error{os.ErrPermission, errors.New("upload source archive: 503")} {
		if sourcearchive.Refused(err) {
			t.Errorf("Refused(%v) = true for a fault of the platform", err)
		}
	}
}

func TestPackRefusesAnEmptyTree(t *testing.T) {
	packed, err := sourcearchive.Pack(bytes.NewReader(tarGz(t, entry{name: "d/", typeflag: tar.TypeDir})), 0, archive.Limits{})
	if !errors.Is(err, sourcearchive.ErrEmptySource) {
		if err == nil {
			packed.Close()
		}
		t.Fatalf("err = %v, want ErrEmptySource", err)
	}
}

func TestUnpackExtractsAVerifiedArchive(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "src/main.go", body: "package main"}), 0)
	dest := t.TempDir()
	files, err := sourcearchive.Unpack(path, got.Digest, got.Size, dest)
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if files != 1 {
		t.Fatalf("files = %d, want 1", files)
	}
	body, err := os.ReadFile(filepath.Join(dest, "src", "main.go"))
	if err != nil || string(body) != "package main" {
		t.Fatalf("extracted %q, %v", body, err)
	}
}

func TestUnpackRefusesAnArchiveThatIsNotTheOneRecorded(t *testing.T) {
	path, got := pack(t, tarGz(t, entry{name: "a", body: "a"}), 0)

	t.Run("wrong size", func(t *testing.T) {
		if _, err := sourcearchive.Unpack(path, got.Digest, got.Size+1, t.TempDir()); !errors.Is(err, sourcearchive.ErrSizeMismatch) {
			t.Fatalf("err = %v, want ErrSizeMismatch", err)
		}
	})
	t.Run("corrupted bytes", func(t *testing.T) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data[len(data)/2] ^= 0xff
		corrupted := filepath.Join(t.TempDir(), "corrupted.tar.gz")
		if err := os.WriteFile(corrupted, data, 0o600); err != nil {
			t.Fatal(err)
		}
		dest := t.TempDir()
		if _, err := sourcearchive.Unpack(corrupted, got.Digest, got.Size, dest); !errors.Is(err, sourcearchive.ErrDigestMismatch) {
			t.Fatalf("err = %v, want ErrDigestMismatch", err)
		}
		if entries, _ := os.ReadDir(dest); len(entries) != 0 {
			t.Fatalf("a corrupted archive wrote %d entries before it was refused", len(entries))
		}
	})
	t.Run("malformed digest", func(t *testing.T) {
		if _, err := sourcearchive.Unpack(path, "../../etc", got.Size, t.TempDir()); !errors.Is(err, sourcearchive.ErrInvalidDigest) {
			t.Fatalf("err = %v, want ErrInvalidDigest", err)
		}
	})
}

// A digest that verifies still goes through the safe extractor: object storage
// is not trusted to hold only archives this package wrote.
func TestUnpackRefusesAnUnsafeArchiveEvenWhenItsDigestMatches(t *testing.T) {
	raw := tarGz(t, entry{name: "../escape", body: "x"})
	path := filepath.Join(t.TempDir(), "unsafe.tar.gz")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, size := sha(t, path)
	if _, err := sourcearchive.Unpack(path, digest, size, t.TempDir()); !errors.Is(err, archive.ErrPathTraversal) {
		t.Fatalf("err = %v, want archive.ErrPathTraversal", err)
	}
}

func TestObjectKeyIsScopedToTheTenantTheDigestAndTheObject(t *testing.T) {
	digest := "aa" + string(bytes.Repeat([]byte("0"), 62))
	const object = "0f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0"
	key := sourcearchive.ObjectKey("team-1", digest, object)
	if want := "team-1/source/sha256/" + digest + "/" + object + ".tar.gz"; key != want {
		t.Fatalf("ObjectKey = %q, want %q", key, want)
	}
	if got, ok := sourcearchive.ParseObjectKey(key); !ok || got != (sourcearchive.Stored{TenantID: "team-1", Digest: digest, ObjectID: object}) {
		t.Fatalf("ParseObjectKey(%q) = %+v, %v", key, got, ok)
	}
	for _, other := range []string{
		"team-1/source/sha256/" + digest + ".tar.gz", // the key of one object per digest
		"team-1/source/sha256/" + digest + "/../" + object + ".tar.gz",
		"team-1/source/sha256/" + digest + "/" + object + ".tar",
		"team-1/cache/" + digest + "/" + object + ".tar.gz",
	} {
		if _, ok := sourcearchive.ParseObjectKey(other); ok {
			t.Errorf("ParseObjectKey(%q) took a key that is not a source object", other)
		}
	}
}
