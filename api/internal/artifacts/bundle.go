// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package artifacts holds the rules of shared artifacts: a static page (index.html)
// with the files it reads, published from a tenant and opened in a sandbox on a
// host of its own. The package has no I/O; the HTTP layer and the store apply
// these rules.
package artifacts

import (
	"fmt"
	"path"
	"strings"
)

const (
	// MaxBundleBytes is the most an artifact version may hold, every file
	// together: 16 MiB, the limit of Claude's artifacts.
	MaxBundleBytes = 16 << 20
	// MaxBundleFiles bounds the files of one version.
	MaxBundleFiles = 500
	// IndexFile is the page an artifact opens on.
	IndexFile = "index.html"

	maxPathLength = 256
)

// CleanFilePath returns p when it is a plain relative file name inside the
// artifact: no leading slash, no "." or ".." segment, no empty segment, no
// backslash and no control character. It never rewrites a path into another
// one; a path that would need cleaning is refused.
func CleanFilePath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("file path is empty")
	}
	if len(p) > maxPathLength {
		return "", fmt.Errorf("file path %.40q... is longer than %d characters", p, maxPathLength)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "", fmt.Errorf("file path %q has a control character or a backslash", p)
		}
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return "", fmt.Errorf("file path %q must be relative and name a file", p)
	}
	for _, segment := range strings.Split(p, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", fmt.Errorf("file path %q has an empty, \".\" or \"..\" segment", p)
		}
	}
	if path.Clean(p) != p {
		return "", fmt.Errorf("file path %q is not in its clean form", p)
	}
	return p, nil
}

// Bundle checks the files of one artifact version as they arrive.
type Bundle struct {
	bytes int64
	files map[string]bool
}

// NewBundle starts an empty bundle.
func NewBundle() *Bundle {
	return &Bundle{files: map[string]bool{}}
}

// Add records one file of size bytes, refusing a bad path, a repeated path and
// anything past the file and size limits.
func (b *Bundle) Add(filePath string, size int64) error {
	p, err := CleanFilePath(filePath)
	if err != nil {
		return err
	}
	if b.files[p] {
		return fmt.Errorf("file %q appears twice in the artifact", p)
	}
	if len(b.files) >= MaxBundleFiles {
		return fmt.Errorf("an artifact holds at most %d files", MaxBundleFiles)
	}
	if size < 0 || b.bytes+size > MaxBundleBytes {
		return fmt.Errorf("an artifact holds at most %d bytes (16 MiB) across its files", MaxBundleBytes)
	}
	b.files[p] = true
	b.bytes += size
	return nil
}

// Complete reports whether the bundle can be published: it needs index.html.
func (b *Bundle) Complete() error {
	if !b.files[IndexFile] {
		return fmt.Errorf("an artifact needs an %s at its root, the page it opens on", IndexFile)
	}
	return nil
}

// Bytes is the size of every file added so far.
func (b *Bundle) Bytes() int64 { return b.bytes }

// Files is the number of files added so far.
func (b *Bundle) Files() int { return len(b.files) }

// contentTypes is a fixed table, so a file is served with the same type on
// every host whatever its system MIME database says.
var contentTypes = map[string]string{
	".html":    "text/html; charset=utf-8",
	".htm":     "text/html; charset=utf-8",
	".css":     "text/css; charset=utf-8",
	".js":      "text/javascript; charset=utf-8",
	".mjs":     "text/javascript; charset=utf-8",
	".json":    "application/json",
	".csv":     "text/csv; charset=utf-8",
	".tsv":     "text/tab-separated-values; charset=utf-8",
	".txt":     "text/plain; charset=utf-8",
	".md":      "text/markdown; charset=utf-8",
	".xml":     "application/xml",
	".svg":     "image/svg+xml",
	".png":     "image/png",
	".jpg":     "image/jpeg",
	".jpeg":    "image/jpeg",
	".gif":     "image/gif",
	".webp":    "image/webp",
	".avif":    "image/avif",
	".ico":     "image/x-icon",
	".woff":    "font/woff",
	".woff2":   "font/woff2",
	".wasm":    "application/wasm",
	".pdf":     "application/pdf",
	".parquet": "application/vnd.apache.parquet",
}

// ContentType is the type an artifact file is served with.
func ContentType(filePath string) string {
	if t, ok := contentTypes[strings.ToLower(path.Ext(filePath))]; ok {
		return t
	}
	return "application/octet-stream"
}
