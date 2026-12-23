// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	_ "github.com/getloopscale/loop-runtime/api/internal/httpio"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// submitLong submits a deploy of project "shop" on a cluster with KEDA whose releases render
// with progressive delivery, with the saved scaling of saved (none when nil), and returns the
// error and how many builds were stored.
func submitLong(t *testing.T, saved *savedRange, apps ...deploycontracts.AppSpec) (error, int) {
	t.Helper()
	return submitLongIn(t, true, saved, apps...)
}

func submitLongIn(t *testing.T, progressive bool, saved *savedRange, apps ...deploycontracts.AppSpec) (error, int) {
	t.Helper()
	bs := newFakeBuildStoreOrch()
	deps := BuildOrchestratorDeps{
		BuildRegistry:       allowingBuildRegistry{},
		RegistryURL:         testRegistryURL,
		Sources:             everySourceRecorded{},
		BuildStore:          bs,
		Locker:              &fakeLockerContainer{},
		Workflow:            &fakeWorkflowSubmitterOrch{workflowID: "wf-1"},
		EventStore:          &fakeEventStoreContainer{},
		KEDAEnabled:         true,
		ProgressiveDelivery: progressive,
	}
	if saved != nil {
		resolver, err := scaling.NewDBScalingResolver(*saved)
		if err != nil {
			t.Fatal(err)
		}
		deps.ScalingResolver = resolver
	}
	_, err := NewBuildOrchestrator(deps).SubmitBuild(context.Background(), deploycontracts.SubmitBuildRequest{
		TenantID: "tn-pro", ProjectID: "shop", Environment: "production", Apps: apps,
	})
	return err, len(bs.builds)
}

func server(name string, as *deploycontracts.AppAutoscalingSpec, replicas int) deploycontracts.AppSpec {
	return deploycontracts.AppSpec{Name: name, Type: "server", Port: 3000, Runtime: "node", Autoscaling: as, Replicas: replicas}
}

func requireNameRefusal(t *testing.T, err error, stored int) {
	t.Helper()
	var lre *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &lre) {
		t.Fatalf("SubmitBuild = %v, want a LoopRuntimeError", err)
	}
	if lre.Code != "SCALED_OBJECT_NAME_TOO_LONG" || errorshttp.Status(lre) != 400 {
		t.Fatalf("code = %s (status %d), want SCALED_OBJECT_NAME_TOO_LONG answered 400: %s", lre.Code, errorshttp.Status(lre), lre.Message)
	}
	if !strings.Contains(lre.Message, "by 1 character,") {
		t.Errorf("message does not say how much to shorten: %s", lre.Message)
	}
	if stored != 0 {
		t.Errorf("%d builds were stored for a refused deploy", stored)
	}
}

// A deploy that scales an app to zero makes a ScaledObject; when its name would pass the 63
// characters KEDA reconciles, the deploy is refused before the build is stored.
func TestSubmitBuildRefusesScaleToZeroWhoseScaledObjectNameKEDACannotReconcile(t *testing.T) {
	err, stored := submitLong(t, nil, server(strings.Repeat("a", 46), &deploycontracts.AppAutoscalingSpec{MinReplicas: 0, MaxReplicas: 3}, 0))
	requireNameRefusal(t, err, stored)
}

// The saved scaling decides what the release renders, so it is what the check reads: a deploy
// that declares one fixed replica for an app saved as scale to zero is refused.
func TestSubmitBuildChecksTheSavedScaling(t *testing.T) {
	err, stored := submitLong(t, &savedRange{min: 0, max: 3}, server(strings.Repeat("a", 46), nil, 1))
	requireNameRefusal(t, err, stored)
}

// What makes no oversized ScaledObject deploys: a name that fits, an HPA of its own declared or
// saved, and fixed replicas.
func TestSubmitBuildAcceptsWhatMakesNoOversizedScaledObject(t *testing.T) {
	long := strings.Repeat("a", 46)
	cases := map[string]struct {
		saved *savedRange
		app   deploycontracts.AppSpec
	}{
		"scale to zero, 63 characters": {nil, server(strings.Repeat("a", 45), &deploycontracts.AppAutoscalingSpec{MinReplicas: 0, MaxReplicas: 3}, 0)},
		"HPA of its own":               {nil, server(long, &deploycontracts.AppAutoscalingSpec{MinReplicas: 1, MaxReplicas: 3}, 0)},
		"saved HPA of its own":         {&savedRange{min: 1, max: 3}, server(long, nil, 1)},
		"fixed replicas":               {nil, server(long, nil, 2)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if err, _ := submitLong(t, c.saved, c.app); err != nil {
				t.Fatalf("SubmitBuild refused it: %v", err)
			}
		})
	}
}

// Without progressive delivery every autoscaled app gets a ScaledObject, so a deploy with an
// HPA range for a long name is refused too.
func TestSubmitBuildWithoutProgressiveDeliveryChecksEveryAutoscaledApp(t *testing.T) {
	err, stored := submitLongIn(t, false, nil, server(strings.Repeat("a", 46), &deploycontracts.AppAutoscalingSpec{MinReplicas: 1, MaxReplicas: 3}, 0))
	requireNameRefusal(t, err, stored)
	if err, _ := submitLongIn(t, false, nil, server(strings.Repeat("a", 46), nil, 2)); err != nil {
		t.Fatalf("fixed replicas refused: %v", err)
	}
}
