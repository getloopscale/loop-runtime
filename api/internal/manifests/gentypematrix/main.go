// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Command gentypematrix writes the type matrix to manifests.TypeMatrixFile. go generate runs it
// in api/internal/manifests.
package main

import (
	"fmt"
	"os"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
)

func main() {
	out, err := manifests.TypeMatrixJSON()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gentypematrix: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(manifests.TypeMatrixFile, out, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "gentypematrix: write %s: %v\n", manifests.TypeMatrixFile, err)
		os.Exit(1)
	}
}
