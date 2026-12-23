// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package archive provides safe tar extraction with security validations.
// Extracted from source/safe_tar.go to be importable by github/ and source/.
package archive

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Extraction safety limits.
const (
	maxDecompressedSize int64 = 5 * 1024 * 1024 * 1024 // 5GB
	maxFileCount              = 100_000
	maxSingleFileSize   int64 = 1 * 1024 * 1024 * 1024 // 1GB
	// maxStreamSize bounds the decompressed tar stream: the file bytes plus
	// headers, padding and anything after the end of the archive.
	maxStreamSize int64 = maxDecompressedSize + 1*1024*1024*1024
)

// Errors returned by SafeExtractTarGz.
var (
	ErrPathTraversal      = errors.New("tar entry path traversal detected")
	ErrSymlinkInArchive   = errors.New("tar entry contains symlink or hardlink")
	ErrDecompressionLimit = errors.New("tar archive exceeds decompression size limit")
	ErrFileCountLimit     = errors.New("tar archive exceeds file count limit")
	// ErrUnsupportedEntry is an entry that is neither a file nor a directory,
	// such as a device or a FIFO. A source tree has no use for one.
	ErrUnsupportedEntry = errors.New("tar entry is neither a regular file nor a directory")
)

// Limits bounds what one archive may expand to. A zero field takes its
// default (DefaultLimits), so a caller sets only the bounds it tightens.
type Limits struct {
	// Entries counts every entry, whatever its type.
	Entries int
	// FileBytes bounds one regular file.
	FileBytes int64
	// TotalBytes bounds the regular files together.
	TotalBytes int64
	// StreamBytes bounds the decompressed stream: files, headers, padding and
	// whatever follows the end of the tar.
	StreamBytes int64
}

// DefaultLimits are the bounds of an extraction that sets none.
var DefaultLimits = Limits{
	Entries:     maxFileCount,
	FileBytes:   maxSingleFileSize,
	TotalBytes:  maxDecompressedSize,
	StreamBytes: maxStreamSize,
}

// Effective is the limits an extraction applies: every zero field takes its
// default.
func (l Limits) Effective() Limits { return l.withDefaults() }

func (l Limits) withDefaults() Limits {
	if l.Entries <= 0 {
		l.Entries = DefaultLimits.Entries
	}
	if l.FileBytes <= 0 {
		l.FileBytes = DefaultLimits.FileBytes
	}
	if l.TotalBytes <= 0 {
		l.TotalBytes = DefaultLimits.TotalBytes
	}
	if l.StreamBytes <= 0 {
		l.StreamBytes = DefaultLimits.StreamBytes
	}
	return l
}

// ExtractOpts configures extraction behavior.
type ExtractOpts struct {
	// StripComponents removes N leading path components from each entry.
	// Equivalent to tar --strip-components=N. GitHub tarballs use 1
	// to remove the "owner-repo-sha/" prefix.
	StripComponents int
	// Limits tightens the bounds of DefaultLimits.
	Limits Limits
}

// SafeExtractTarGz extracts a gzip-compressed tar archive into targetDir
// with strict security validation:
//   - Only regular files and directories: links, devices and FIFOs are refused
//   - No path traversal
//   - Every bound of Limits (DefaultLimits unless opts tightens them)
//   - The gzip stream must end intact: its checksum and length are verified
//
// Returns the number of files extracted.
func SafeExtractTarGz(archivePath, targetDir string, opts *ExtractOpts) (int, error) {
	f, err := os.Open(archivePath) //nolint:gosec // G304 expected: archivePath is caller-validated trusted tmp path
	if err != nil {
		return 0, fmt.Errorf("open archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	return SafeExtractTarGzReader(f, targetDir, opts)
}

// SafeExtractTarGzReader extracts from an io.Reader instead of a file path.
func SafeExtractTarGzReader(r io.Reader, targetDir string, opts *ExtractOpts) (int, error) {
	var o ExtractOpts
	if opts != nil {
		o = *opts
	}
	return extractTarGz(r, targetDir, o.StripComponents, o.Limits.withDefaults())
}

func extractTarGz(r io.Reader, targetDir string, stripN int, limits Limits) (int, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, fmt.Errorf("gzip reader: %w", err)
	}
	defer func() { _ = gz.Close() }()

	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return 0, fmt.Errorf("resolve target dir: %w", err)
	}

	stream := &boundedReader{r: gz, left: limits.StreamBytes}
	tr := tar.NewReader(stream)
	budget := extractionBudget{limits: limits}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return budget.files, fmt.Errorf("read tar header: %w", err)
		}
		if err := extractEntry(tr, hdr, absTarget, stripN, &budget); err != nil {
			return budget.files, err
		}
	}
	// The tar ends before the gzip stream does: the checksum and length in
	// the gzip trailer are verified only when the stream is read to its end,
	// and what lies past the tar still counts against the stream bound.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return budget.files, fmt.Errorf("read past the end of the tar: %w", err)
	}
	return budget.files, nil
}

// boundedReader fails once more than left bytes have been read through it.
type boundedReader struct {
	r    io.Reader
	left int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, fmt.Errorf("%w: the decompressed stream is larger than allowed", ErrDecompressionLimit)
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return n, fmt.Errorf("%w: the decompressed stream is larger than allowed", ErrDecompressionLimit)
	}
	return n, err
}

// extractEntry charges one entry to the budget, refuses every type but a
// directory or a regular file, and materialises it.
func extractEntry(tr io.Reader, hdr *tar.Header, absTarget string, stripN int, budget *extractionBudget) error {
	if err := budget.admitEntry(); err != nil {
		return err
	}
	switch hdr.Typeflag {
	case tar.TypeXGlobalHeader:
		// Archive-wide metadata (GitHub records the commit in it), not a path.
		return nil
	case tar.TypeSymlink, tar.TypeLink:
		return fmt.Errorf("%w: %s", ErrSymlinkInArchive, hdr.Name)
	case tar.TypeDir, tar.TypeReg:
	default:
		return fmt.Errorf("%w: %s has type %q", ErrUnsupportedEntry, hdr.Name, hdr.Typeflag)
	}
	name := hdr.Name
	if stripN > 0 {
		if name = stripComponents(name, stripN); name == "" {
			return nil
		}
	}
	destPath, rel, err := resolveEntryPath(absTarget, name, hdr.Name)
	if err != nil {
		return err
	}
	if hdr.Typeflag == tar.TypeDir {
		if err := os.MkdirAll(destPath, 0o750); err != nil {
			return fmt.Errorf("mkdir %s: %w", rel, err)
		}
		return nil
	}
	if err := budget.admitFile(rel, hdr.Size); err != nil {
		return err
	}
	return writeRegularFile(tr, destPath, rel, hdr)
}

// resolveEntryPath maps an entry name to a path inside absTarget, rejecting
// absolute names and any name that resolves outside the target.
func resolveEntryPath(absTarget, name, original string) (dest, rel string, err error) {
	rel = filepath.Clean(name)
	if filepath.IsAbs(rel) {
		return "", "", fmt.Errorf("%w: absolute path %s", ErrPathTraversal, original)
	}
	// After Clean a ".." component can only lead the path; a name that merely
	// starts with two dots ("..app") is an ordinary component. The check below
	// confines the result to the target whatever the name.
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: %s", ErrPathTraversal, original)
	}
	dest = filepath.Join(absTarget, rel)
	if dest != absTarget && !strings.HasPrefix(dest, absTarget+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: resolved path %s escapes %s", ErrPathTraversal, dest, absTarget)
	}
	return dest, rel, nil
}

// writeRegularFile copies exactly hdr.Size bytes of the entry to destPath.
// tar.Reader never yields more than the declared size, and a short entry
// (truncated archive) fails the copy.
func writeRegularFile(tr io.Reader, destPath, rel string, hdr *tar.Header) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o750); err != nil {
		return fmt.Errorf("mkdir parent for %s: %w", rel, err)
	}
	outFile, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o755) //nolint:gosec // G304 false positive: destPath validated by resolveEntryPath
	if err != nil {
		return fmt.Errorf("create %s: %w", rel, err)
	}
	_, copyErr := io.CopyN(outFile, tr, hdr.Size)
	closeErr := outFile.Close()
	if copyErr != nil {
		return fmt.Errorf("write %s: %w", rel, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", rel, closeErr)
	}
	return nil
}

// extractionBudget tracks what an extraction has consumed against its limits.
type extractionBudget struct {
	limits     Limits
	entries    int
	files      int
	totalBytes int64
}

// admitEntry charges one entry of any type, before it is looked at.
func (b *extractionBudget) admitEntry() error {
	b.entries++
	if b.entries > b.limits.Entries {
		return fmt.Errorf("%w: exceeded %d entries", ErrFileCountLimit, b.limits.Entries)
	}
	return nil
}

// admitFile charges one regular file of the declared size, before any of its
// bytes are written.
func (b *extractionBudget) admitFile(rel string, size int64) error {
	b.files++
	if size > b.limits.FileBytes {
		return fmt.Errorf("%w: file %s is %d bytes (max %d)", ErrDecompressionLimit, rel, size, b.limits.FileBytes)
	}
	b.totalBytes += size
	if b.totalBytes > b.limits.TotalBytes {
		return fmt.Errorf("%w: total size exceeds %d bytes", ErrDecompressionLimit, b.limits.TotalBytes)
	}
	return nil
}

// stripComponents removes n leading path components from a tar entry name.
func stripComponents(name string, n int) string {
	for i := 0; i < n; i++ {
		idx := strings.IndexByte(name, '/')
		if idx < 0 {
			return ""
		}
		name = name[idx+1:]
	}
	return name
}
