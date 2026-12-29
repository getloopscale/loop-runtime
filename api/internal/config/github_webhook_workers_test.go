// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package config

import (
	"strings"
	"testing"
)

// GitHub webhook deliveries run on a fixed pool of workers per API pod (#879).
// Two by default: a 20 MB push takes 4.2 s of CPU to pack and a 100 MB one
// 14.2 s, and four at once starve the API's 500m limit.
func TestLoad_GitHubWebhookWorkersDefaultsToTwo(t *testing.T) {
	if got := Load().GitHubWebhookWorkers; got != 2 {
		t.Fatalf("GitHubWebhookWorkers = %d, want 2", got)
	}
	t.Setenv("GITHUB_WEBHOOK_WORKERS", "6")
	if got := Load().GitHubWebhookWorkers; got != 6 {
		t.Fatalf("GitHubWebhookWorkers with GITHUB_WEBHOOK_WORKERS=6 = %d", got)
	}
}

// No worker processes nothing, and each worker holds a database connection while
// it runs, so the pool cannot take every connection of the pod.
func TestLoad_RefusesGitHubWebhookWorkersOutsideTheConnectionPool(t *testing.T) {
	// 4294967296 is 0 once narrowed to the int32 of DB_MAX_CONNS, and passed (#879).
	for _, tc := range []struct{ workers, maxConns string }{{"0", "25"}, {"-1", "25"}, {"25", "25"}, {"30", "25"}, {"65", "100"}, {"4294967296", "25"}} {
		t.Setenv("GITHUB_WEBHOOK_WORKERS", tc.workers)
		t.Setenv("DB_MAX_CONNS", tc.maxConns)
		cfg := Load()
		err := cfg.Validate()
		if err == nil {
			err = cfg.ValidateGitHubWebhookWorkers()
		}
		if err == nil || !strings.Contains(err.Error(), "GITHUB_WEBHOOK_WORKERS") {
			t.Errorf("workers %s, max conns %s: Validate() = %v, want an error naming GITHUB_WEBHOOK_WORKERS", tc.workers, tc.maxConns, err)
		}
	}
}

// A process that runs no webhook workers (the controller) does not refuse to
// start over their number: with DB_MAX_CONNS=4, 4 workers stopped the
// controller, which validates the same configuration (#879).
func TestValidate_LeavesTheWorkersToTheProcessThatRunsThem(t *testing.T) {
	t.Setenv("GITHUB_WEBHOOK_WORKERS", "4")
	t.Setenv("DB_MAX_CONNS", "4")
	t.Setenv("DB_MIN_CONNS", "1")
	cfg := Load()
	if err := cfg.Validate(); err != nil && strings.Contains(err.Error(), "GITHUB_WEBHOOK_WORKERS") {
		t.Errorf("Validate() = %v, want no GITHUB_WEBHOOK_WORKERS error", err)
	}
	if err := cfg.ValidateGitHubWebhookWorkers(); err == nil {
		t.Error("ValidateGitHubWebhookWorkers() = nil, want 4 workers refused with DB_MAX_CONNS=4")
	}
}
