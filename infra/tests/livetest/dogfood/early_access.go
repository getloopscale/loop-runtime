// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// CoreContextEnv names the kubectl context of the cluster that runs the console.
const CoreContextEnv = "LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT"

// GrantEarlyAccess lets email create an account: the console admits a new account only for
// an address on its early access list (getloopscale/loop-console#844). It runs
// infra/staging/grant-early-access.sh, from the suite's directory, on the context
// CoreContextEnv names.
func GrantEarlyAccess(ctx context.Context, email string) error {
	core := os.Getenv(CoreContextEnv)
	if core == "" {
		return fmt.Errorf("set %s to the kubectl context of the console's cluster: a new account needs early access", CoreContextEnv)
	}
	cmd := exec.CommandContext(ctx, "bash", "../../../staging/grant-early-access.sh", core, email) //nolint:gosec // the journey's own context and address
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("grant early access to a new address: %w: %s", err, truncate(strings.TrimSpace(string(out)), 300))
	}
	return nil
}
