// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package sourcearchive is the one format in which a build receives its source:
// a gzip-compressed tar of the project tree, named by the SHA-256 digest of its
// bytes. An upload, a GitHub push, a preview, a redeploy and a recovered build
// all hand the build the same kind of object, and none of them needs Git.
//
// Pack turns a tar.gz into the canonical archive: every entry passes the safe
// extractor (no path traversal, no links, size and count limits), and the tree
// is written back in lexical order with fixed metadata, so one tree always gives
// one digest. Unpack is the build side: it checks the size and digest the API
// recorded before a single entry is written, then extracts through the same safe
// extractor, because object storage is not trusted to hold only archives that
// Pack wrote.
package sourcearchive

import (
	"archive/tar"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
)

// Errors a caller tells apart.
var (
	// ErrEmptySource is a tree with no regular file: nothing to build.
	ErrEmptySource = errors.New("source archive holds no file")
	// ErrInvalidDigest is a digest that is not 64 lowercase hexadecimal digits.
	ErrInvalidDigest = errors.New("source archive digest is not a SHA-256 in hexadecimal")
	// ErrSizeMismatch is an archive whose length differs from the recorded one.
	ErrSizeMismatch = errors.New("source archive size differs from the recorded size")
	// ErrDigestMismatch is an archive whose bytes differ from the recorded digest.
	ErrDigestMismatch = errors.New("source archive digest differs from the recorded digest")
	// ErrArchiveTooLarge is a compressed archive past MaxArchiveBytes.
	ErrArchiveTooLarge = errors.New("source archive is larger than allowed")
	// ErrWorkspaceCollision is an archive entry whose name the workspace
	// already holds: an unpack never overwrites or merges into it.
	ErrWorkspaceCollision = errors.New("source archive entry already exists in the workspace")
)

// MaxArchiveBytes bounds a compressed source archive as it arrives, whether
// uploaded or downloaded from GitHub.
const MaxArchiveBytes int64 = 500 * 1024 * 1024

// Refused reports whether err is the archive itself being refused (not gzip,
// truncated, corrupt, unsafe, past a limit or empty), as opposed to a fault of
// the platform such as a full disk or a failed upload. The first is the caller's
// to fix; the second is not.
func Refused(err error) bool {
	var corrupt flate.CorruptInputError
	return errors.Is(err, ErrEmptySource) ||
		errors.Is(err, ErrArchiveTooLarge) ||
		errors.Is(err, archive.ErrUnsupportedEntry) ||
		errors.Is(err, archive.ErrPathTraversal) ||
		errors.Is(err, archive.ErrSymlinkInArchive) ||
		errors.Is(err, archive.ErrDecompressionLimit) ||
		errors.Is(err, archive.ErrFileCountLimit) ||
		errors.Is(err, gzip.ErrHeader) ||
		errors.Is(err, gzip.ErrChecksum) ||
		errors.Is(err, tar.ErrHeader) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &corrupt)
}

// Archive identifies a packed source: the SHA-256 of its bytes and their count.
type Archive struct {
	Digest string
	Size   int64
}

// Uploader stores an object; the API's S3-compatible client satisfies it.
type Uploader interface {
	Upload(ctx context.Context, bucket, key string, data io.Reader) error
}

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidDigest reports whether digest is a SHA-256 in lowercase hexadecimal.
func ValidDigest(digest string) bool { return digestPattern.MatchString(digest) }

// ObjectKey is where one object of a tenant's archive lives in the source
// bucket: under its digest, named by the publish attempt that wrote it. Two
// publishes of the same tree write two objects, so a removal, which names one
// object, never reaches an object written after it.
func ObjectKey(tenantID, digest, objectID string) string {
	return tenantID + "/source/sha256/" + digest + "/" + objectID + ".tar.gz"
}

var objectIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidObjectID reports whether id names an object: a UUID in lowercase.
func ValidObjectID(id string) bool { return objectIDPattern.MatchString(id) }

// canonicalTime is the modification time every entry carries, so the digest
// depends on the tree alone.
var canonicalTime = time.Unix(0, 0).UTC()

// Packed is a canonical archive on disk, with the validated tree it was
// written from. Close removes both.
type Packed struct {
	Archive
	// Path is the canonical archive.
	Path string
	// Tree is the extracted tree: every entry passed the safe extractor, so a
	// caller reads a file of the project from it, never from the raw input.
	Tree string
	work string
}

// Close removes the archive and its tree.
func (p *Packed) Close() { _ = os.RemoveAll(p.work) }

// Pack reads a tar.gz, drops strip leading path components from each entry
// (1 for a GitHub tarball, whose entries sit under "owner-repo-sha/"), and
// writes the canonical archive to a private temporary directory. limits
// tightens archive.DefaultLimits; the zero value keeps them.
func Pack(r io.Reader, strip int, limits archive.Limits) (*Packed, error) {
	work, err := os.MkdirTemp("", "loop-runtime-source-*")
	if err != nil {
		return nil, fmt.Errorf("create work dir: %w", err)
	}
	p := &Packed{Tree: filepath.Join(work, "tree"), Path: filepath.Join(work, "source.tar.gz"), work: work}
	if err := p.fill(r, strip, limits); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func (p *Packed) fill(r io.Reader, strip int, limits archive.Limits) error {
	if err := os.Mkdir(p.Tree, 0o700); err != nil {
		return fmt.Errorf("create tree dir: %w", err)
	}
	files, err := archive.SafeExtractTarGzReader(r, p.Tree, &archive.ExtractOpts{StripComponents: strip, Limits: limits})
	if err != nil {
		return fmt.Errorf("read source archive: %w", err)
	}
	if files == 0 {
		return ErrEmptySource
	}
	// The canonical archive also names the directories the upload only implied, and
	// the runner extracts it with the default limits: it must fit both budgets.
	maxEntries := min(limits.Effective().Entries, archive.DefaultLimits.Entries)
	p.Archive, err = writeCanonical(p.Tree, p.Path, maxEntries)
	return err
}

// Upload stores the canonical archive under key (ObjectKey).
func (p *Packed) Upload(ctx context.Context, up Uploader, bucket, key string) error {
	f, err := os.Open(p.Path)
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := up.Upload(ctx, bucket, key, f); err != nil {
		return fmt.Errorf("upload source archive: %w", err)
	}
	return nil
}

// writeCanonical writes the tree under root as a tar.gz with entries in lexical
// order, fixed ownership and time, and only the executable bit kept from the
// mode; it returns the digest and size of what it wrote. A tree of more than
// maxEntries entries, directories included, is refused.
func writeCanonical(root, path string, maxEntries int) (Archive, error) {
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: path is inside Pack's private work dir
	if err != nil {
		return Archive{}, fmt.Errorf("create archive: %w", err)
	}
	hash := sha256.New()
	counted := &countingWriter{w: io.MultiWriter(out, hash)}
	gz, err := gzip.NewWriterLevel(counted, gzip.BestCompression)
	if err != nil {
		_ = out.Close()
		return Archive{}, fmt.Errorf("gzip writer: %w", err)
	}
	gz.ModTime = canonicalTime
	tw := tar.NewWriter(gz)

	entries := 0
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if entries++; entries > maxEntries {
			return fmt.Errorf("%w: the canonical archive has more than %d entries", archive.ErrFileCountLimit, maxEntries)
		}
		return writeEntry(tw, root, p, d)
	})
	closeErr := errors.Join(tw.Close(), gz.Close(), out.Close())
	if walkErr != nil {
		return Archive{}, fmt.Errorf("write archive: %w", walkErr)
	}
	if closeErr != nil {
		return Archive{}, fmt.Errorf("finish archive: %w", closeErr)
	}
	return Archive{Digest: hex.EncodeToString(hash.Sum(nil)), Size: counted.n}, nil
}

func writeEntry(tw *tar.Writer, root, p string, d fs.DirEntry) error {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return err
	}
	name := filepath.ToSlash(rel)
	info, err := d.Info()
	if err != nil {
		return err
	}
	hdr := &tar.Header{Name: name, ModTime: canonicalTime, Format: tar.FormatPAX}
	switch {
	case d.IsDir():
		hdr.Typeflag, hdr.Name, hdr.Mode = tar.TypeDir, name+"/", 0o755
		return tw.WriteHeader(hdr)
	case info.Mode().IsRegular():
		hdr.Typeflag, hdr.Size, hdr.Mode = tar.TypeReg, info.Size(), 0o644
		if info.Mode().Perm()&0o111 != 0 {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(p) //nolint:gosec // G304: p comes from walking Pack's private tree
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		return errors.Join(copyErr, f.Close())
	default:
		// The safe extractor writes only files and directories.
		return fmt.Errorf("unexpected entry %s of mode %s", name, info.Mode())
	}
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Stage packs a tar.gz and uploads the canonical archive under the tenant's key.
func Stage(ctx context.Context, up Uploader, bucket, tenantID string, r io.Reader, strip int, limits archive.Limits) (Archive, error) {
	p, err := Pack(r, strip, limits)
	if err != nil {
		return Archive{}, err
	}
	defer p.Close()
	if err := p.Upload(ctx, up, bucket, tenantID); err != nil {
		return Archive{}, err
	}
	return p.Archive, nil
}

// Verify checks that the file at path has the recorded size and digest.
func Verify(path, digest string, size int64) error {
	f, err := os.Open(path) //nolint:gosec // G304: the caller names the archive it downloaded
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	return verifyOpen(f, digest, size)
}

// verifyOpen checks the size and digest of an open file, from its start.
func verifyOpen(f *os.File, digest string, size int64) error {
	if !ValidDigest(digest) {
		return fmt.Errorf("%w: %q", ErrInvalidDigest, digest)
	}
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat archive: %w", err)
	}
	if info.Size() != size {
		return fmt.Errorf("%w: %d bytes, recorded %d", ErrSizeMismatch, info.Size(), size)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(f, 0, size)); err != nil {
		return fmt.Errorf("read archive: %w", err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != digest {
		return fmt.Errorf("%w: %s, recorded %s", ErrDigestMismatch, got, digest)
	}
	return nil
}

// Unpack verifies the archive at path against the recorded digest and size and
// extracts it into dest. The bytes verified are the bytes extracted: one
// descriptor is opened, hashed and then read from its start, so the file
// cannot change between the two. Extraction happens in a private directory
// inside dest and is moved into place only once it succeeded, so a refused
// archive leaves dest as it was. dest may hold entries the archive does not
// name (a fresh volume has lost+found); an entry the archive also names is
// refused, never overwritten.
func Unpack(path, digest string, size int64, dest string) (int, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the caller names the archive it downloaded
	if err != nil {
		return 0, fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := verifyOpen(f, digest, size); err != nil {
		return 0, err
	}
	private, err := os.MkdirTemp(dest, ".source-unpack-*")
	if err != nil {
		return 0, fmt.Errorf("create private unpack dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(private) }()
	files, err := archive.SafeExtractTarGzReader(io.NewSectionReader(f, 0, size), private, nil)
	if err != nil {
		return 0, fmt.Errorf("extract source archive: %w", err)
	}
	if err := moveEntries(private, dest); err != nil {
		return 0, err
	}
	return files, nil
}

func moveEntries(from, to string) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return fmt.Errorf("read unpacked tree: %w", err)
	}
	for _, e := range entries {
		if _, err := os.Lstat(filepath.Join(to, e.Name())); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrWorkspaceCollision, e.Name())
		}
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
			return fmt.Errorf("move %s into the workspace: %w", e.Name(), err)
		}
	}
	return nil
}
