// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// The API and the controller run the self-check when they are given only its
// flag, and start as usual with any other arguments.
func TestRunSelfCheckRunsOnlyOnItsFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code, handled := sourcearchive.RunSelfCheck("api", []string{"--source-self-check"}, &stdout, &stderr)
	if !handled || code != 0 || !strings.Contains(stdout.String(), "api: source self-check passed") {
		t.Fatalf("RunSelfCheck = %d, %v; stdout %q, stderr %q", code, handled, stdout.String(), stderr.String())
	}
	for _, args := range [][]string{nil, {"--leader-elect"}, {"--source-self-check", "x"}} {
		if _, handled := sourcearchive.RunSelfCheck("api", args, &stdout, &stderr); handled {
			t.Fatalf("RunSelfCheck handled %q", args)
		}
	}
}
