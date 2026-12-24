// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// deploy_error of GET /api/v1/builds/{id} is the reason of the build's latest deploy
// failure event, whichever of the four ended the deploy. It read only
// deploy.sync_failed, so a failed push, which ends the deploy with
// deploy.delivery_failed alone, had none.
func TestTheDeployErrorIsTheLatestDeployFailureOfTheBuild(t *testing.T) {
	ctx := context.Background()
	adapter := &db.PgxAdapter{Pool: workerPool(t)}
	events := store.NewPostgresEventStore(adapter, adapter)
	prefix := fmt.Sprintf("build-deploy-error-%x", time.Now().UnixNano())
	t.Cleanup(func() {
		if _, err := adapter.Exec(ctx, "DELETE FROM sse_events WHERE build_id LIKE $1", prefix+"%"); err != nil {
			t.Errorf("clean up the streams: %v", err)
		}
	})
	appendEvent := func(buildID, eventType string, data map[string]string) {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatalf("marshal %s: %v", eventType, err)
		}
		if _, err := events.Append(ctx, buildID, eventType, raw); err != nil {
			t.Fatalf("append %s to %s: %v", eventType, buildID, err)
		}
	}

	for name, tc := range map[string]struct {
		events [][2]string // event type, reason
		want   string
	}{
		"a failed push":                {[][2]string{{"deploy.delivery_failed", "the push failed"}}, "the push failed"},
		"a push the reaper timed out":  {[][2]string{{"deploy.git_push_failed", "the push timed out"}}, "the push timed out"},
		"a release the reaper failed":  {[][2]string{{"deploy.failed", "the release timed out"}}, "the release timed out"},
		"a sync that failed":           {[][2]string{{"deploy.sync_failed", "the sync failed"}}, "the sync failed"},
		"a retry that failed later":    {[][2]string{{"deploy.sync_failed", "first"}, {"deploy.delivery_failed", "second"}}, "second"},
		"a deploy that did not fail":   {[][2]string{{"deploy.completed", "done"}, {"build.failed", "not a deploy failure"}}, ""},
		"a build with no event at all": {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			buildID := fmt.Sprintf("%s-%x", prefix, time.Now().UnixNano())
			for _, e := range tc.events {
				appendEvent(buildID, e[0], map[string]string{"reason": e[1]})
			}
			got, err := events.DeployFailureReason(ctx, buildID)
			if err != nil {
				t.Fatalf("DeployFailureReason: %v", err)
			}
			if got != tc.want {
				t.Errorf("deploy_error = %q, want %q", got, tc.want)
			}
		})
	}

	// An event written before reason existed carries its text under error.
	buildID := prefix + "-legacy"
	appendEvent(buildID, "deploy.git_push_failed", map[string]string{"error": "written under error"})
	if got, err := events.DeployFailureReason(ctx, buildID); err != nil || got != "written under error" {
		t.Errorf("deploy_error = %q, %v; want the text under error", got, err)
	}
}
