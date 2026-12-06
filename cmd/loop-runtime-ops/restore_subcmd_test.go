// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"os"
	"path/filepath"
	"testing"
)

const twoContexts = `apiVersion: v1
kind: Config
current-context: core
clusters:
- name: core
  cluster: {server: https://core.example.test}
- name: cell
  cluster: {server: https://cell.example.test}
users:
- name: u
  user: {token: not-a-real-token}
contexts:
- name: core
  context: {cluster: core, user: u}
- name: cell
  context: {cluster: cell, user: u}
`

// The restore talks to the API server of the context it is given, and to the current one
// otherwise; a context that does not exist stops it before any request.
func TestRestoreRESTConfigFollowsTheContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(twoContexts), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)

	for context, host := range map[string]string{"": "https://core.example.test", "cell": "https://cell.example.test"} {
		cfg, err := restoreRESTConfig(context)
		if err != nil {
			t.Fatalf("context %q: %v", context, err)
		}
		if cfg.Host != host {
			t.Errorf("context %q: host %s, want %s", context, cfg.Host, host)
		}
	}
	if _, err := restoreRESTConfig("absent"); err == nil {
		t.Fatal("a context that does not exist was accepted")
	}
}
