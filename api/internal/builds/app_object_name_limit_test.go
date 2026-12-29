// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// submitIn submits a deploy of apps to project on a cluster with or without progressive
// delivery, and returns the error and how many builds were stored.
func submitIn(t *testing.T, project string, progressive bool, apps ...deploycontracts.AppSpec) (error, int) {
	t.Helper()
	bs := newFakeBuildStoreOrch()
	_, err := NewBuildOrchestrator(BuildOrchestratorDeps{
		BuildRegistry:       allowingBuildRegistry{},
		RegistryURL:         "registry.test/tenants",
		Sources:             everySourceRecorded{},
		BuildStore:          bs,
		Locker:              &fakeLockerContainer{},
		Workflow:            &fakeWorkflowSubmitterOrch{workflowID: "wf-1"},
		EventStore:          &fakeEventStoreContainer{},
		KEDAEnabled:         true,
		ProgressiveDelivery: progressive,
	}).SubmitBuild(context.Background(), deploycontracts.SubmitBuildRequest{
		TenantID: "tn-pro", ProjectID: project, Environment: "production", Apps: apps,
	})
	return err, len(bs.builds)
}

func worker(name string) deploycontracts.AppSpec {
	return deploycontracts.AppSpec{Name: name, Type: "worker", Runtime: "node", Replicas: 1}
}

func requireAppNameRefusal(t *testing.T, err error, stored int, wantInMessage string) {
	t.Helper()
	var lre *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &lre) {
		t.Fatalf("SubmitBuild = %v, want a LoopRuntimeError", err)
	}
	if lre.Code != "APP_NAME_TOO_LONG" || errorshttp.Status(lre) != 400 {
		t.Fatalf("code = %s (status %d), want APP_NAME_TOO_LONG answered 400: %s", lre.Code, errorshttp.Status(lre), lre.Message)
	}
	for _, want := range []string{wantInMessage, "at most 63"} {
		if !strings.Contains(lre.Message, want) {
			t.Errorf("message does not say %q: %s", want, lre.Message)
		}
	}
	if stored != 0 {
		t.Errorf("%d builds were stored for a refused deploy", stored)
	}
}

// #1428: a project of 60 characters and an app 'api' make names past 63 characters; the deploy
// is refused when the names are given, not when the release renders.
func TestSubmitBuildRefusesAppWhoseObjectNameExceeds63(t *testing.T) {
	project := strings.Repeat("p", 60)
	err, stored := submitIn(t, project, false, server("api", nil, 1))
	requireAppNameRefusal(t, err, stored, "tls-"+project+"-api has 68 characters")
	if !strings.Contains(err.Error(), "by 5 characters.") {
		t.Errorf("message does not say how much to shorten: %v", err)
	}
}

// Names that make exactly 63 characters deploy.
func TestSubmitBuildAcceptsAppAtTheLimit(t *testing.T) {
	// tls-shop-<54> = 63 characters.
	if err, _ := submitIn(t, "shop", false, server(strings.Repeat("a", 54), nil, 1)); err != nil {
		t.Fatalf("SubmitBuild = %v, want the deploy accepted", err)
	}
}

// A worker is held to <project>-<app> alone; a server also to its certificate Secret
// tls-<project>-<app>; and under progressive delivery to its canary Service
// <project>-<app>-canary.
func TestSubmitBuildAppNameLimitByTypeAndDelivery(t *testing.T) {
	cases := map[string]struct {
		progressive bool
		app         deploycontracts.AppSpec
		refused     string
	}{
		"worker at 63":             {false, worker(strings.Repeat("a", 58)), ""},
		"worker at 64":             {false, worker(strings.Repeat("a", 59)), "has 64 characters"},
		"worker progressive at 63": {true, worker(strings.Repeat("a", 58)), ""},
		"server at 64":             {false, server(strings.Repeat("a", 55), nil, 1), "has 64 characters"},
		"server progressive at 63": {true, server(strings.Repeat("a", 51), nil, 1), ""},
		"server progressive at 64": {true, server(strings.Repeat("a", 52), nil, 1), "-canary has 64 characters"},
		"server 52, no delivery":   {false, server(strings.Repeat("a", 52), nil, 1), ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err, stored := submitIn(t, "shop", c.progressive, c.app)
			if c.refused == "" {
				if err != nil {
					t.Fatalf("SubmitBuild = %v, want the deploy accepted", err)
				}
				return
			}
			requireAppNameRefusal(t, err, stored, c.refused)
		})
	}
}
