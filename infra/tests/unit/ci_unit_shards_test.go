// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"flag"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/cishards"
)

var updateCIShards = flag.String("update-ci-shards", "",
	"rewrite "+cishards.ListFile+" from a go test -v log of this package's CI shards, split by measured time")

// This package outgrew go test's default 10 minute timeout in one CI job: run 52499649164
// killed it at 600 s, after green runs of 386 s to 583 s. CI runs it in the infra-unit
// shards of the go job instead, each with the tests testdata/ci-shards.tsv gives it, and
// each under half the timeout. A new test fails here until the list names it: run
// `go test ./unit/ -run TestEveryUnitTestRunsInExactlyOneCIShard -update-ci-shards <log>`
// with the -v log of the shards, or add it by hand to the lightest one.
func TestEveryUnitTestRunsInExactlyOneCIShard(t *testing.T) {
	cishards.Check(t, cishards.Config{
		Package:  "unit",
		Count:    3,
		Ceiling:  300,
		Workflow: filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"),
	}, *updateCIShards)
}
