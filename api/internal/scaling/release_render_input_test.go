// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
)

// The render input of a release is its own environment's: a promote asks it for a release of
// the target, and gets the target's saved scaling, never the source's.
func TestReleaseRenderInputIsTheEnvironmentOfTheRelease(t *testing.T) {
	for env, want := range map[string]int{"production": 4, "staging": 2} {
		// A scaler of its own each time: the fake build store hands out one slice of apps,
		// which the render scales in place, where the database returns a new one.
		scaler, _, _ := runningShop(nil)
		scaler.Configs = &fakeScalingStore{get: func(_ context.Context, _, _, env, app string) (*store.ScalingConfig, error) {
			if env == "production" && app == "api" {
				return &store.ScalingConfig{MinReplicas: 4, MaxReplicas: 4}, nil
			}
			return nil, store.ErrScalingConfigNotFound
		}}
		running, err := scaler.Releases.GetActiveByEnv(context.Background(), "tn-1", "shop", "production")
		if err != nil {
			t.Fatal(err)
		}
		rel := *running
		rel.ID, rel.Environment = "rel-"+env, env
		in, err := scaler.ReleaseRenderInput(context.Background(), &rel)
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if in.Environment != env || in.ReleaseID != rel.ID || in.BuildID != "build-1" {
			t.Errorf("%s: input names %s, release %s, build %s", env, in.Environment, in.ReleaseID, in.BuildID)
		}
		var replicas int
		for _, app := range in.Apps {
			if app.Name == "api" {
				replicas = app.Replicas
			}
		}
		if replicas != want {
			t.Errorf("%s: api renders %d replicas, want %d", env, replicas, want)
		}
	}
}
