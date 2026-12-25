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

// deploy_error and deploy_error_code of GET /api/v1/builds/{id} are the reason and
// reason_code of the build's latest deploy failure event, whichever of the four ended the
// deploy, or of its build.failed when the delivery outbox refused the deploy. It read only
// deploy.sync_failed, so a failed push, which ends the deploy with deploy.delivery_failed
// alone, had none.
func TestTheDeployErrorIsTheLatestDeployFailureOfTheBuild(t *testing.T) {
	ctx := context.Background()
	adapter := &db.PgxAdapter{Pool: seedPool(t)}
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
		events   []map[string]string // each with its event_type under "type"
		want     string
		wantCode string
	}{
		"a failed push":               {[]map[string]string{{"type": "deploy.delivery_failed", "reason": "the push failed", "reason_code": "DELIVERY_FAILED"}}, "the push failed", "DELIVERY_FAILED"},
		"a push the reaper timed out": {[]map[string]string{{"type": "deploy.git_push_failed", "reason": "the push timed out", "reason_code": "DELIVERY_TIMEOUT"}}, "the push timed out", "DELIVERY_TIMEOUT"},
		"a release the reaper failed": {[]map[string]string{{"type": "deploy.failed", "reason": "the release timed out", "reason_code": "RELEASE_TIMEOUT"}}, "the release timed out", "RELEASE_TIMEOUT"},
		"a sync that failed":          {[]map[string]string{{"type": "deploy.sync_failed", "reason": "the sync failed", "reason_code": "SYNC_TIMEOUT"}}, "the sync failed", "SYNC_TIMEOUT"},
		"a failure with no code":      {[]map[string]string{{"type": "deploy.sync_failed", "reason": "written before codes"}}, "written before codes", ""},
		"a retry that failed later": {[]map[string]string{
			{"type": "deploy.sync_failed", "reason": "first", "reason_code": "SYNC_TIMEOUT"},
			{"type": "deploy.delivery_failed", "reason": "second", "reason_code": "DELIVERY_FAILED"},
		}, "second", "DELIVERY_FAILED"},
		"a deploy the outbox refused":   {[]map[string]string{{"type": "build.failed", "reason": "[ENVIRONMENT_RECOVERING] it recovers", "reason_code": "ENVIRONMENT_RECOVERING"}}, "[ENVIRONMENT_RECOVERING] it recovers", "ENVIRONMENT_RECOVERING"},
		"a conflict the outbox refused": {[]map[string]string{{"type": "build.failed", "reason": "[DELIVERY_OPERATION_CONFLICT] another release", "reason_code": "DELIVERY_OPERATION_CONFLICT"}}, "[DELIVERY_OPERATION_CONFLICT] another release", "DELIVERY_OPERATION_CONFLICT"},
		"a build that failed to build":  {[]map[string]string{{"type": "build.failed", "reason": "npm ci failed", "reason_code": "BUILD_FAILED"}}, "", ""},
		"a deploy that did not fail":    {[]map[string]string{{"type": "deploy.completed", "reason": "done"}, {"type": "build.failed", "reason": "not a deploy failure"}}, "", ""},
		"a build with no event at all":  {nil, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			buildID := fmt.Sprintf("%s-%x", prefix, time.Now().UnixNano())
			for _, e := range tc.events {
				data := map[string]string{}
				for k, v := range e {
					if k != "type" {
						data[k] = v
					}
				}
				appendEvent(buildID, e["type"], data)
			}
			got, err := events.DeployFailure(ctx, buildID)
			if err != nil {
				t.Fatalf("DeployFailure: %v", err)
			}
			if got.Reason != tc.want || got.Code != tc.wantCode {
				t.Errorf("deploy failure = %+v, want reason %q and code %q", got, tc.want, tc.wantCode)
			}
		})
	}

	// An event written before reason existed carries its text under error.
	buildID := prefix + "-legacy"
	appendEvent(buildID, "deploy.git_push_failed", map[string]string{"error": "written under error"})
	if got, err := events.DeployFailure(ctx, buildID); err != nil || got.Reason != "written under error" {
		t.Errorf("deploy failure = %+v, %v; want the text under error", got, err)
	}
}
