// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The removal of an environment's last app through the service the DELETE route calls, against
// a real PostgreSQL (#1999): the operation is asked for with the empty snapshot from the ACTIVE
// release, its end leaves the environment Empty, and the next deploy serves a release again.

func (f *rollbackFixture) remover() *release.OperatorRemoveApp {
	return release.NewOperatorRemoveApp(release.OperatorRemoveAppDeps{
		Outbox:   &store.PostgresDeliveryOutbox{DB: f.pool},
		Pool:     f.pool.Pool,
		Releases: store.NewReleaseStoreSqlc(f.pool),
		Render:   f.renders,
	})
}

func (f *rollbackFixture) removal(app string) release.RemoveAppRequest {
	return release.RemoveAppRequest{
		TenantID: doutTenant, ProjectID: f.project, Environment: rollbackEnvironment, App: app,
		CorrelationID: "corr-remove-app",
	}
}

func (f *rollbackFixture) empty(t *testing.T) bool {
	t.Helper()
	empty, err := (&store.PostgresDeliveryOutbox{DB: f.pool}).EnvironmentEmpty(asTenant(doutTenant), doutTenant, f.project, rollbackEnvironment)
	if err != nil {
		t.Fatalf("read whether %s/%s is empty: %v", f.project, rollbackEnvironment, err)
	}
	return empty
}

func refusalCode(t *testing.T, err error) (string, string) {
	t.Helper()
	var coded *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &coded) {
		t.Fatalf("%v is not a coded refusal", err)
	}
	return coded.Code, coded.Message
}

func TestTheServiceRemovesTheLastAppAndTheNextDeployServesAgain(t *testing.T) {
	f := newRollbackFixture(t, "request")
	served := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	app := f.renders[served].Apps[0].Name
	if f.empty(t) {
		t.Fatal("an environment that serves a release reads Empty")
	}

	answer, err := f.remover().RemoveApp(asTenant(doutTenant), f.removal(app))
	if err != nil {
		t.Fatalf("remove the last app %s: %v", app, err)
	}
	if answer.ReleaseID != served {
		t.Errorf("the removal was prepared from release %s, want the ACTIVE %s", answer.ReleaseID, served)
	}
	f.ended(t, answer.OperationID, ports.DeliveryTransitionSucceeded)

	f.wantStatuses(t, map[string]string{served: "SUPERSEDED"})
	if !f.empty(t) {
		t.Error("the environment whose last app was removed does not read Empty")
	}
	// Asked again, there is no app left to remove.
	if _, err := f.remover().RemoveApp(asTenant(doutTenant), f.removal(app)); err == nil {
		t.Error("a second removal of the same app was accepted")
	} else if code, _ := refusalCode(t, err); code != loopruntimeerrors.ErrNoActiveRelease.Code {
		t.Errorf("a second removal answered %s, want %s", code, loopruntimeerrors.ErrNoActiveRelease.Code)
	}

	next := f.deployed(t, "v2", ports.DeliveryTransitionSucceeded)
	f.wantStatuses(t, map[string]string{next: "ACTIVE"})
	if f.empty(t) {
		t.Error("the environment reads Empty after a deploy served a release again")
	}
}

func TestTheServiceRefusesARemovalWhileADeployWaitsAndNamesIt(t *testing.T) {
	f := newRollbackFixture(t, "request")
	served := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	app := f.renders[served].Apps[0].Name
	build, result := f.completedBuild(t, f.project, rollbackEnvironment)
	waiting, err := f.deploy.Deploy(asTenant(doutTenant), build, result)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}

	_, err = f.remover().RemoveApp(asTenant(doutTenant), f.removal(app))
	if err == nil {
		t.Fatal("a removal was accepted while a deploy runs")
	}
	code, message := refusalCode(t, err)
	if code != loopruntimeerrors.ErrOperationInProgress.Code {
		t.Fatalf("refusal %s, want %s: %v", code, loopruntimeerrors.ErrOperationInProgress.Code, err)
	}
	for _, want := range []string{waiting.OperationID, "deploy", "wait for it to end and ask for the removal again"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not say %q", message, want)
		}
	}
	f.wantStatuses(t, map[string]string{served: "ACTIVE"})
}

func TestTheServiceRefusesTheRemovalOfAnAppTheReleaseDoesNotRun(t *testing.T) {
	f := newRollbackFixture(t, "request")
	served := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)

	_, err := f.remover().RemoveApp(asTenant(doutTenant), f.removal("not-"+f.renders[served].Apps[0].Name))
	if code, _ := refusalCode(t, err); code != loopruntimeerrors.ErrAppNotFound.Code {
		t.Fatalf("refusal %s, want %s", code, loopruntimeerrors.ErrAppNotFound.Code)
	}
	f.wantStatuses(t, map[string]string{served: "ACTIVE"})
}

func TestTheServiceRefusesARemovalFromAnEnvironmentNotRegisteredForDelivery(t *testing.T) {
	f := newRollbackFixture(t, "request")
	served := f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	req := f.removal(f.renders[served].Apps[0].Name)
	req.Environment = "staging"

	_, err := f.remover().RemoveApp(asTenant(doutTenant), req)
	if code, _ := refusalCode(t, err); code != loopruntimeerrors.ErrAppRemovalNotSupported.Code {
		t.Fatalf("refusal %s, want %s", code, loopruntimeerrors.ErrAppRemovalNotSupported.Code)
	}
	empty, err := (&store.PostgresDeliveryOutbox{DB: f.pool}).EnvironmentEmpty(asTenant(doutTenant), doutTenant, f.project, "staging")
	if err != nil || empty {
		t.Errorf("an environment not registered for delivery reads Empty %v (%v), want false", empty, err)
	}
}
