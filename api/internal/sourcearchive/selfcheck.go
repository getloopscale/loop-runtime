// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/getloopscale/loop-runtime/api/internal/archive"
)

// SelfCheckFlag is the argument that makes a binary of the source path run
// SelfCheck and exit, so CI can run it inside the final image, as the user and
// with the filesystem the image runs with.
const SelfCheckFlag = "--source-self-check"

// SelfCheck runs the source path end to end on an archive it writes: pack to
// the canonical form in the temporary directory, verify the digest and size,
// extract and read the file back.
func SelfCheck() error {
	const name, body = "self-check.txt", "source-self-check\n"
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}); err != nil {
		return err
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	packed, err := Pack(&raw, 0, archive.Limits{})
	if err != nil {
		return fmt.Errorf("pack: %w", err)
	}
	defer packed.Close()
	if err := Verify(packed.Path, packed.Digest, packed.Size); err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	parent, err := os.MkdirTemp("", "source-self-check-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(parent) }()
	dest := filepath.Join(parent, "source")
	if _, err := Unpack(packed.Path, packed.Digest, packed.Size, dest); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, name)) //nolint:gosec // G304: a fixed name inside a directory this function created
	if err != nil {
		return err
	}
	if string(got) != body {
		return fmt.Errorf("unpacked %q, packed %q", got, body)
	}
	return nil
}

// RunSelfCheck runs SelfCheck when args is exactly SelfCheckFlag and reports
// the exit code; handled is false for any other arguments, which the caller
// runs as usual.
func RunSelfCheck(binary string, args []string, stdout, stderr io.Writer) (code int, handled bool) {
	if len(args) != 1 || args[0] != SelfCheckFlag {
		return 0, false
	}
	if err := SelfCheck(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: source self-check failed: %v\n", binary, err)
		return 1, true
	}
	_, _ = fmt.Fprintf(stdout, "%s: source self-check passed\n", binary)
	return 0, true
}
