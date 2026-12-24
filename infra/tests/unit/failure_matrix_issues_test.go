//go:build matrixissues

// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// The issues that owe a proof are read from GitHub, with GH_TOKEN or GITHUB_TOKEN. No token and
// no answer are failures: an owner that cannot be checked is not checked.
func TestFailureMatrixOwedProofsCiteOpenIssues(t *testing.T) {
	m := readFailureMatrix(t)
	token := os.Getenv("GH_TOKEN")
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	if token == "" {
		t.Fatal("set GH_TOKEN or GITHUB_TOKEN: the issues that owe a proof are read from GitHub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	state := githubIssueState(&http.Client{Timeout: 20 * time.Second}, "https://api.github.com", token, sleepCtx)
	for _, problem := range closedOwers(ctx, m, state) {
		t.Error(problem)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
