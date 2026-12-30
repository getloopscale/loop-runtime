// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/dockertest"
)

// The gate (infra/tools/heavy-gate) runs the tests that call dockertest.Require in a job with a
// Docker daemon and the rest where there is none. A test that runs docker without declaring it
// would run where there is no daemon, and fail there or, outside CI, skip.
func TestEveryTestThatRunsDockerDeclaresIt(t *testing.T) {
	dockertest.Check(t, ".")
}
