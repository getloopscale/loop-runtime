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
	"strings"
	"syscall"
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
// publishes its tree as the directory dest, which must be missing or empty.
// The bytes verified are the bytes extracted: one descriptor is opened, hashed
// and then read from its start, so the file cannot change between the two.
//
// The tree appears whole or not at all. It is extracted into a private
// directory in .source-unpack beside dest, a directory no destination may be
// or sit in, and published by one rename, so a refused archive or a
// crash leaves dest as it was. The archive's identity (digest, size, file
// count) is recorded beside dest before the rename. A later attempt, after a
// crash, removes the private directories of earlier attempts, and keeps a
// dest already published from the same archive (returning its file count
// without reading path); a dest that holds anything else is refused with
// ErrWorkspaceCollision, never overwritten.
//
// Attempts can overlap (a retry while an earlier pod still runs on the same
// node and volume). An exclusive lock on a file beside dest is held from the
// first look at dest to the publication, so an attempt never removes the
// private directory of one that is still extracting: every private directory
// it finds belongs to an attempt that died.
func Unpack(path, digest string, size int64, dest string) (int, error) {
	// The path dest resolves to, from the working directory, is the one that
	// is judged, locked and published: a relative name says nothing of where
	// it lands.
	dest, err := filepath.Abs(dest)
	if err != nil {
		return 0, fmt.Errorf("resolve the destination %s: %w", dest, err)
	}
	for _, part := range strings.Split(filepath.ToSlash(dest), "/") {
		if part == privateSpace {
			return 0, fmt.Errorf("%w: %s is inside %s, which holds only the private directories of unpacks", ErrWorkspaceCollision, dest, privateSpace)
		}
	}
	parent, name := filepath.Split(filepath.Clean(dest))
	unlock, err := lockWorkspace(filepath.Join(parent, "."+name+".lock"))
	if err != nil {
		return 0, err
	}
	defer unlock()
	identityPath := filepath.Join(parent, "."+name+".identity")
	if files, done, err := publishedEarlier(dest, identityPath, digest, size); err != nil || done {
		return files, err
	}
	f, err := os.Open(path) //nolint:gosec // G304: the caller names the archive it downloaded
	if err != nil {
		return 0, fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := verifyOpen(f, digest, size); err != nil {
		return 0, err
	}
	// The private directories of this destination only, in the space that
	// holds nothing else: another destination has its own lock, and its
	// attempt may still run. A prefix compared as a string, never a glob: a
	// name can hold pattern characters.
	space := filepath.Join(parent, privateSpace)
	if err := os.MkdirAll(space, 0o750); err != nil {
		return 0, fmt.Errorf("create the private unpack space: %w", err)
	}
	privatePrefix := privateUnpackPrefix(name)
	entries, err := os.ReadDir(space)
	if err != nil {
		return 0, fmt.Errorf("list earlier unpack dirs: %w", err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), privatePrefix) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(space, e.Name())); err != nil {
			return 0, fmt.Errorf("remove the unpack dir of an earlier attempt: %w", err)
		}
	}
	private, err := os.MkdirTemp(space, privatePrefix+"*")
	if err != nil {
		return 0, fmt.Errorf("create private unpack dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(private) }()
	files, err := archive.SafeExtractTarGzReader(extractReader(io.NewSectionReader(f, 0, size)), private, nil)
	if err != nil {
		return 0, fmt.Errorf("extract source archive: %w", err)
	}
	if err := writeIdentity(identityPath, digest, size, files); err != nil {
		return 0, err
	}
	// rename(2) replaces a missing or empty directory in one step; dest holding
	// anything (a concurrent attempt published first) fails it. os.Rename
	// refuses any existing directory, so the system call is used directly.
	if err := syscall.Rename(private, dest); err != nil {
		if files, done, perr := publishedEarlier(dest, identityPath, digest, size); perr == nil && done {
			return files, nil
		}
		return 0, fmt.Errorf("%w: publish the source as %s: %w", ErrWorkspaceCollision, dest, err)
	}
	return files, nil
}

// extractReader wraps the reader Unpack extracts from; tests replace it to pause
// an extraction halfway.
var extractReader = func(r io.Reader) io.Reader { return r }

// lockWait runs when the workspace lock is held by another attempt, just
// before Unpack waits for it; tests replace it to know the wait began.
var lockWait = func() {}

// publishedEarlier reports whether dest already holds the tree of this archive,
// published by an earlier attempt, with its file count. A missing or empty dest
// is not published; any other content is a collision.
func publishedEarlier(dest, identityPath, digest string, size int64) (int, bool, error) {
	entries, err := os.ReadDir(dest)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(entries) == 0) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read %s: %w", dest, err)
	}
	raw, err := os.ReadFile(identityPath) //nolint:gosec // G304: beside the dest the caller names
	if err != nil {
		return 0, false, fmt.Errorf("%w: %s holds entries and no recorded archive", ErrWorkspaceCollision, dest)
	}
	var gotDigest string
	var gotSize int64
	var files int
	if _, err := fmt.Sscanf(string(raw), "%s %d %d", &gotDigest, &gotSize, &files); err != nil || gotDigest != digest || gotSize != size {
		return 0, false, fmt.Errorf("%w: %s holds the tree of another archive (%q)", ErrWorkspaceCollision, dest, strings.TrimSpace(string(raw)))
	}
	return files, true, nil
}

// lockWorkspace takes an exclusive flock(2) on path, waiting for the holder,
// and returns its release. The lock goes with the process: an attempt that
// dies releases it. flock is held by the kernel of the node, which is where
// every pod mounting the ReadWriteOnce volume runs.
func lockWorkspace(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: beside the dest the caller names
	if err != nil {
		return nil, fmt.Errorf("open the workspace lock: %w", err)
	}
	// Try first without waiting, so a held lock is seen as such (lockWait).
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		lockWait()
		for {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
			if !errors.Is(err, syscall.EINTR) {
				break
			}
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock the workspace: %w", err)
	}
	return func() { _ = f.Close() }, nil
}

// writeIdentity records the archive whose tree is published at dest, through a
// temporary file of its own and a rename, so a reader sees all of it or none.
func writeIdentity(identityPath, digest string, size int64, files int) error {
	tmp, err := os.CreateTemp(filepath.Dir(identityPath), filepath.Base(identityPath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("record the unpacked archive: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, werr := fmt.Fprintf(tmp, "%s %d %d\n", digest, size, files)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return fmt.Errorf("record the unpacked archive: %w", err)
	}
	if err := os.Rename(tmp.Name(), identityPath); err != nil {
		return fmt.Errorf("record the unpacked archive: %w", err)
	}
	return nil
}

// privateSpace is the directory, beside every destination, that holds the
// private directories of the attempts and nothing else: no destination may be
// it or sit in it, so a published tree is never taken for an attempt's
// leftover.
const privateSpace = ".source-unpack"

// privateUnpackPrefix names the private directories of the destination name
// inside privateSpace: the hash of the name, fixed in length, so no other
// destination's prefix starts with it, whatever the two names hold.
func privateUnpackPrefix(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:]) + "-"
}

// privateUnpackPath is the path prefix of the private directories of dest.
func privateUnpackPath(dest string) string {
	parent, name := filepath.Split(filepath.Clean(dest))
	return filepath.Join(parent, privateSpace, privateUnpackPrefix(name))
}
