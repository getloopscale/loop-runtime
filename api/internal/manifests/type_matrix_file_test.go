// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"os"
	"testing"
)

// The operators module reads the type matrix from the file go generate writes: a change of
// kindRegistry or objectContracts that does not regenerate it fails here.
func TestTypeMatrixFileIsCurrent(t *testing.T) {
	want, err := TypeMatrixJSON()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(TypeMatrixFile)
	if err != nil {
		t.Fatalf("read %s: %v; write it with go generate ./internal/manifests/ in api", TypeMatrixFile, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is not the type matrix of this build; write it with go generate ./internal/manifests/ in api", TypeMatrixFile)
	}
}
