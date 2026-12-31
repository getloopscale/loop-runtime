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

// registeringDelivery is a delivery that tells whether an environment is registered for its
// cell's operator. Only Registered is called by a submit.
type registeringDelivery struct {
	deploycontracts.DeliveryActivator
	registered bool
	asked      int
}

func (d *registeringDelivery) Registered(context.Context, string, string, string) (bool, error) {
	d.asked++
	return d.registered, nil
}

func submitTo(t *testing.T, delivery *registeringDelivery, apps ...deploycontracts.AppSpec) (error, int) {
	t.Helper()
	bs := newFakeBuildStoreOrch()
	_, err := NewBuildOrchestrator(BuildOrchestratorDeps{
		BuildRegistry: allowingBuildRegistry{},
		RegistryURL:   testRegistryURL,
		Sources:       everySourceRecorded{},
		BuildStore:    bs,
		Locker:        &fakeLockerContainer{},
		Workflow:      &fakeWorkflowSubmitterOrch{workflowID: "wf-1"},
		EventStore:    &fakeEventStoreContainer{},
		KEDAEnabled:   true,
		Delivery:      delivery,
	}).SubmitBuild(context.Background(), deploycontracts.SubmitBuildRequest{
		TenantID: "tn-pro", ProjectID: "shop", Environment: "production", Apps: apps,
	})
	return err, len(bs.builds)
}

// A deploy that scales an app to zero in an environment its cell's operator delivers is
// refused before the build is stored: that cell does not serve an app at zero yet (#2027).
// The message names the app, the field and its value, and says what to set instead.
func TestSubmitBuildRefusesScaleToZeroOnAnOperatorCell(t *testing.T) {
	delivery := &registeringDelivery{registered: true}
	err, stored := submitTo(t, delivery,
		server("api", &deploycontracts.AppAutoscalingSpec{MinReplicas: 1, MaxReplicas: 3}, 0),
		server("web", &deploycontracts.AppAutoscalingSpec{MinReplicas: 0, MaxReplicas: 3}, 0))
	var lre *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &lre) || lre.Code != "SCALE_TO_ZERO_UNAVAILABLE" || errorshttp.Status(lre) != 400 {
		t.Fatalf("SubmitBuild = %v, want SCALE_TO_ZERO_UNAVAILABLE answered 400", err)
	}
	for _, want := range []string{"App 'web'", "min_replicas 0", "#2027", "1 or more"} {
		if !strings.Contains(lre.Message, want) {
			t.Errorf("message %q does not say %q", lre.Message, want)
		}
	}
	if stored != 0 {
		t.Errorf("%d builds were stored for a refused deploy", stored)
	}
}

// The same deploy to an environment delivered through GitOps is accepted, and a deploy with no
// app at zero does not read the registration at all.
func TestSubmitBuildAcceptsScaleToZeroOffAnOperatorCell(t *testing.T) {
	gitOps := &registeringDelivery{}
	if err, stored := submitTo(t, gitOps, server("web", &deploycontracts.AppAutoscalingSpec{MinReplicas: 0, MaxReplicas: 3}, 0)); err != nil || stored != 1 {
		t.Fatalf("SubmitBuild = %v with %d builds stored, want accepted", err, stored)
	}
	operator := &registeringDelivery{registered: true}
	if err, stored := submitTo(t, operator, server("web", &deploycontracts.AppAutoscalingSpec{MinReplicas: 1, MaxReplicas: 3}, 0)); err != nil || stored != 1 {
		t.Fatalf("SubmitBuild of min 1 = %v with %d builds stored, want accepted", err, stored)
	}
	if operator.asked != 0 {
		t.Errorf("the registration was read %d times for a deploy with no app at zero", operator.asked)
	}
}
