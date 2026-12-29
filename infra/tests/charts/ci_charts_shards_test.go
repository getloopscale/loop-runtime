// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"flag"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/cishards"
)

var updateCIShards = flag.String("update-ci-shards", "",
	"rewrite "+cishards.ListFile+" from a go test -v log of this package's CI shards, split by measured time")

// This package took 376 s of the infra shard's 7.9 minutes in batch run 52529082515. CI
// runs it in the infra-charts shards of the go job, each with the tests
// testdata/ci-shards.tsv gives it. A new test fails here until the list names it: run
// `go test ./charts/ -run TestEveryChartsTestRunsInExactlyOneCIShard -update-ci-shards <log>`
// with the -v log of the shards, or add it by hand to the lightest one.
func TestEveryChartsTestRunsInExactlyOneCIShard(t *testing.T) {
	cishards.Check(t, cishards.Config{
		Package:  "charts",
		Count:    3,
		Ceiling:  150,
		Workflow: filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"),
	}, *updateCIShards)
}
