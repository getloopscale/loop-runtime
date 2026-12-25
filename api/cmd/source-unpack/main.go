// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command source-unpack is the build's only way into its source: it checks a
// downloaded archive against the digest and size the API recorded, then
// extracts it through the safe extractor. It runs in the clone step of every
// build (charts/loop-runtime-build-cwts, cwt-clone.yaml) in place of Git.
//
//	source-unpack --archive /tmp/source.tar.gz --digest <sha256> --size <bytes> --dest /workspace
//
// --self-check packs, verifies and unpacks a small archive of its own, so the
// release of the build templates can prove the runner image it selected can
// prepare a source before it applies a template that relies on it.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("source-unpack", flag.ContinueOnError)
	flags.SetOutput(stderr)
	archivePath := flags.String("archive", "", "path of the downloaded source archive")
	digest := flags.String("digest", "", "SHA-256 the API recorded for the archive, in hexadecimal")
	size := flags.Int64("size", 0, "length in bytes the API recorded for the archive")
	dest := flags.String("dest", "", "directory to extract the source into")
	selfCheck := flags.Bool("self-check", false, "pack, verify and unpack a small archive, then exit")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *selfCheck {
		if err := sourcearchive.SelfCheck(); err != nil {
			_, _ = fmt.Fprintf(stderr, "source-unpack: self-check failed: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, "source-unpack: self-check passed")
		return 0
	}
	if *archivePath == "" || *digest == "" || *size <= 0 || *dest == "" {
		_, _ = fmt.Fprintln(stderr, "source-unpack: --archive, --digest, --size and --dest are all required")
		return 2
	}
	files, err := sourcearchive.Unpack(*archivePath, *digest, *size, *dest)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "source-unpack: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "source-unpack: %d files verified and extracted into %s\n", files, *dest)
	return 0
}
