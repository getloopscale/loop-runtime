// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/config"
)

// smallPool is a configuration whose default four webhook workers would take
// every connection of the database pool.
func smallPool() config.Config {
	return config.Config{DBMaxConns: 4, GitHubWebhookWorkers: 4}
}

// An API with a webhook secret and no GitHub App starts no webhook workers, and
// it refused to start over their number all the same (#879).
func TestSetupGitHub_StartsWhenTheWebhookWorkersDoNotRun(t *testing.T) {
	t.Setenv("GITHUB_WEBHOOK_SECRET", "webhook-secret")
	t.Setenv("GITHUB_APP_ID", "")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "")

	deps, err := setupGitHub(nil, nil, &StoreDeps{}, nil, &K8sDeps{}, smallPool(), nil, context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err != nil {
		t.Fatalf("setupGitHub = %v, want no error: no worker runs", err)
	}
	if deps.WebhookHandler != nil {
		t.Error("a webhook handler was set up without a GitHub App")
	}
}

// Where the workers do start, more of them than the pool serves is refused
// before any of them runs.
func TestSetupGitHub_RefusesMoreWebhookWorkersThanThePoolServes(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_WEBHOOK_SECRET", "webhook-secret")
	t.Setenv("GITHUB_APP_ID", "77")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})))

	_, err = setupGitHub(nil, nil, &StoreDeps{}, &builds.BuildOrchestrator{}, &K8sDeps{}, smallPool(), nil, context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err == nil || !strings.Contains(err.Error(), "GITHUB_WEBHOOK_WORKERS") {
		t.Fatalf("setupGitHub = %v, want the GITHUB_WEBHOOK_WORKERS refusal", err)
	}
}
