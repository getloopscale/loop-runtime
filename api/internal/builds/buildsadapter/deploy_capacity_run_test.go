// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package buildsadapter

import (
	"context"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
)

type demandRecorder struct{ got []placement.Demand }

func (d *demandRecorder) CheckDemand(_ context.Context, req placement.AdmitRequest) error {
	d.got = append(d.got, req.Demand)
	return nil
}

// A run holds capacity only while a workflow runs it, and its start reserves that: a deploy
// that adds a run asks the cell for what the same deploy without it asks.
func TestDeployDemandLeavesRunsOut(t *testing.T) {
	rec := &demandRecorder{}
	check := &DeployCapacityCheck{Capacity: rec}
	web := buildshttp.AppInput{Name: "web", Type: "server", Port: 8080}
	run := buildshttp.AppInput{Name: "extract", Type: "run", TimeoutSeconds: 900}
	for _, apps := range [][]buildshttp.AppInput{{web}, {web, run}} {
		if _, err := check.CheckDeploy(context.Background(), "tn", "agents", "production", apps); err != nil {
			t.Fatal(err)
		}
	}
	if rec.got[0] != rec.got[1] {
		t.Errorf("demand with the run %+v, without it %+v; the run must add nothing", rec.got[1], rec.got[0])
	}
	if rec.got[0] == (placement.Demand{}) {
		t.Error("the server's demand is zero; the check measures nothing")
	}
}
