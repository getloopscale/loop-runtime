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
)

// Refused reports whether err is the archive itself being refused (not gzip,
// truncated, corrupt, unsafe, past a limit or empty), as opposed to a fault of
// the platform such as a full disk or a failed upload. The first is the caller's
// to fix; the second is not.
func Refused(err error) bool {
	var corrupt flate.CorruptInputError
	return errors.Is(err, ErrEmptySource) ||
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

// ObjectKey is where a tenant's archive lives in the source bucket. The digest
// is the name, so storing the same tree twice writes the same object.
func ObjectKey(tenantID, digest string) string {
	return tenantID + "/source/sha256/" + digest + ".tar.gz"
}

// canonicalTime is the modification time every entry carries, so the digest
// depends on the tree alone.
var canonicalTime = time.Unix(0, 0).UTC()

// Pack reads a tar.gz, drops strip leading path components from each entry
// (1 for a GitHub tarball, whose entries sit under "owner-repo-sha/"), and
// writes the canonical archive to a private temporary file. The caller removes
// it with cleanup, which is nil when err is not.
func Pack(r io.Reader, strip int) (path string, got Archive, cleanup func(), err error) {
	work, err := os.MkdirTemp("", "loop-runtime-source-*")
	if err != nil {
		return "", Archive{}, nil, fmt.Errorf("create work dir: %w", err)
	}
	remove := func() { _ = os.RemoveAll(work) }

	tree := filepath.Join(work, "tree")
	if err := os.Mkdir(tree, 0o700); err != nil {
		remove()
		return "", Archive{}, nil, fmt.Errorf("create tree dir: %w", err)
	}
	files, err := archive.SafeExtractTarGzReader(r, tree, &archive.ExtractOpts{StripComponents: strip})
	if err != nil {
		remove()
		return "", Archive{}, nil, fmt.Errorf("read source archive: %w", err)
	}
	if files == 0 {
		remove()
		return "", Archive{}, nil, ErrEmptySource
	}

	path = filepath.Join(work, "source.tar.gz")
	got, err = writeCanonical(tree, path)
	if err != nil {
		remove()
		return "", Archive{}, nil, err
	}
	return path, got, remove, nil
}

// writeCanonical writes the tree under root as a tar.gz with entries in lexical
// order, fixed ownership and time, and only the executable bit kept from the
// mode; it returns the digest and size of what it wrote.
func writeCanonical(root, path string) (Archive, error) {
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

	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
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
func Stage(ctx context.Context, up Uploader, bucket, tenantID string, r io.Reader, strip int) (Archive, error) {
	path, got, cleanup, err := Pack(r, strip)
	if err != nil {
		return Archive{}, err
	}
	defer cleanup()
	f, err := os.Open(path) //nolint:gosec // G304: path is inside Pack's private work dir
	if err != nil {
		return Archive{}, fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := up.Upload(ctx, bucket, ObjectKey(tenantID, got.Digest), f); err != nil {
		return Archive{}, fmt.Errorf("upload source archive: %w", err)
	}
	return got, nil
}

// Verify checks that the file at path has the recorded size and digest.
func Verify(path, digest string, size int64) error {
	if !ValidDigest(digest) {
		return fmt.Errorf("%w: %q", ErrInvalidDigest, digest)
	}
	f, err := os.Open(path) //nolint:gosec // G304: the caller names the archive it downloaded
	if err != nil {
		return fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat archive: %w", err)
	}
	if info.Size() != size {
		return fmt.Errorf("%w: %d bytes, recorded %d", ErrSizeMismatch, info.Size(), size)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return fmt.Errorf("read archive: %w", err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != digest {
		return fmt.Errorf("%w: %s, recorded %s", ErrDigestMismatch, got, digest)
	}
	return nil
}

// Unpack verifies the archive at path against the recorded digest and size, then
// extracts it into dest through the safe extractor. It returns the file count.
func Unpack(path, digest string, size int64, dest string) (int, error) {
	if err := Verify(path, digest, size); err != nil {
		return 0, err
	}
	files, err := archive.SafeExtractTarGz(path, dest, nil)
	if err != nil {
		return files, fmt.Errorf("extract source archive: %w", err)
	}
	return files, nil
}
