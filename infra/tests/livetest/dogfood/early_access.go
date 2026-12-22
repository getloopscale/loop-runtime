// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// CoreContextEnv names the kubectl context of the cluster that runs the console.
const CoreContextEnv = "LOOP_RUNTIME_DOGFOOD_CORE_CONTEXT"

// ValidationWave is the early access wave the validation grants its own identities in.
// It gets the plan's limits and nothing more.
const ValidationWave = "validate"

// GrantEarlyAccess lets email create an account: the console admits a new account only for
// an address on its early access list (getloopscale/loop-console#844). The address is
// granted in wave. It runs infra/staging/grant-early-access.sh, from the suite's
// directory, on the context CoreContextEnv names.
func GrantEarlyAccess(ctx context.Context, wave, email string) error {
	core := os.Getenv(CoreContextEnv)
	if core == "" {
		return fmt.Errorf("set %s to the kubectl context of the console's cluster: a new account needs early access", CoreContextEnv)
	}
	cmd := exec.CommandContext(ctx, "bash", "../../../staging/grant-early-access.sh", core, wave, email) //nolint:gosec // the journey's own context, wave and address
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("grant early access to a new address: %w: %s", err, truncate(strings.TrimSpace(string(out)), 300))
	}
	return nil
}

// FirstWave is the wave whose accounts the console gives the first wave's limits
// (EARLY_ACCESS_FIRST_WAVE, getloopscale/loop-console#879), read from the console's
// ConfigMap on the context CoreContextEnv names.
func FirstWave(ctx context.Context) (string, error) {
	core := os.Getenv(CoreContextEnv)
	if core == "" {
		return "", fmt.Errorf("set %s to the kubectl context of the console's cluster: the first wave is the console's setting", CoreContextEnv)
	}
	cmd := exec.CommandContext(ctx, "kubectl", "--context", core, "-n", "loop-runtime-system", //nolint:gosec // the journey's own context
		"get", "configmap", "loop-console", "-o", "jsonpath={.data.EARLY_ACCESS_FIRST_WAVE}")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read the console's first wave: %w: %s", err, truncate(strings.TrimSpace(stderr.String()), 300))
	}
	wave := strings.TrimSpace(string(out))
	if wave == "" {
		return "", fmt.Errorf("the console on %s sets no EARLY_ACCESS_FIRST_WAVE (config.earlyAccessFirstWave of the loop-console chart)", core)
	}
	return wave, nil
}

// VerifyAddress marks the first address of a Kratos identity verified through the admin
// API at adminURL. Following the verification mail does the same; a journey's sink address
// never delivers that mail, so the journey stands in for the click.
func VerifyAddress(ctx context.Context, client *http.Client, adminURL, id string) error {
	patch, err := json.Marshal([]map[string]any{
		{"op": "replace", "path": "/verifiable_addresses/0/verified", "value": true},
		{"op": "replace", "path": "/verifiable_addresses/0/status", "value": "completed"},
	})
	if err != nil {
		return err
	}
	target := strings.TrimRight(adminURL, "/") + "/admin/identities/" + url.PathEscape(id)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, target, bytes.NewReader(patch))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("PATCH /admin/identities/%s: %w", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("PATCH /admin/identities/%s: HTTP %d", id, resp.StatusCode)
	}
	return nil
}
