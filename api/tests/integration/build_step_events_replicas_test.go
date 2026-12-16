// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every replica watches the build cluster's workflows. A step of a build reaches the
// build's stream once, however many replicas saw it (#580).
func TestAPIReplicasWriteEachBuildStepEventOnce(t *testing.T) {
	pool := seedPool(t)
	ctx := context.Background()
	buildID := fmt.Sprintf("build-%x", time.Now().UnixNano())
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DELETE FROM sse_events WHERE build_id = $1", buildID); err != nil {
			t.Errorf("clean up the stream: %v", err)
		}
	})

	cluster := newFakeKubernetes(t, map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata":   map[string]any{"name": "loop-runtime-build-" + buildID + "-abcde", "namespace": "argo"},
		"status": map[string]any{"nodes": map[string]any{
			"clone": map[string]any{
				"type": "Pod", "phase": "Succeeded", "displayName": "git-clone(0)",
				"startedAt": "2026-12-15T10:00:00Z", "finishedAt": "2026-12-15T10:00:05Z",
			},
			// The first attempt failed and Argo ran the step again: two attempts are two
			// failures or successes, each of them told once.
			"build-0": map[string]any{
				"type": "Pod", "phase": "Failed", "displayName": "build-image(0)", "message": "exit code 1",
				"startedAt": "2026-12-15T10:00:06Z", "finishedAt": "2026-12-15T10:00:09Z",
			},
			"build-1": map[string]any{
				"type": "Pod", "phase": "Running", "displayName": "build-image(1)",
				"startedAt": "2026-12-15T10:00:12Z",
			},
		}},
	})
	startAPIReplicas(t, 2, cluster, t.TempDir())

	want := []string{
		"build.step.failed build-image 2026-12-15T10:00:06Z",
		"build.step.started build-image 2026-12-15T10:00:06Z",
		"build.step.started build-image 2026-12-15T10:00:12Z",
		"build.step.started git-clone 2026-12-15T10:00:00Z",
		"build.step.succeeded git-clone 2026-12-15T10:00:00Z",
	}
	// Each replica lists the workflows every 2 s and answers only after its watcher
	// started: eight more lists are at least three passes of each.
	passes := cluster.workflowLists.Load() + 8
	for deadline := time.Now().Add(30 * time.Second); cluster.workflowLists.Load() < passes; {
		if time.Now().After(deadline) {
			t.Fatalf("the watchers listed the workflows %d times, want %d", cluster.workflowLists.Load(), passes)
		}
		time.Sleep(100 * time.Millisecond)
	}

	rows, err := pool.Query(ctx, `
		SELECT event_type || ' ' || (data->>'step_name') || ' ' || (data->>'started_at')
		FROM sse_events WHERE build_id = $1`, buildID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		got = append(got, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the stream holds %d events, want %d:\ngot:\n  %s\nwant:\n  %s",
			len(got), len(want), strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}
