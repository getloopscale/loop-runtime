// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The request of a pause and a resume through release.OperatorConfiguration, against a real
// PostgreSQL: the pause is read from the environment's operations, the rule refuses a second
// pause and a resume of a running environment, and the same Idempotency-Key answers the same
// operation whatever the pause is by then.

func (f *rollbackFixture) configurations() *release.OperatorConfiguration {
	return release.NewOperatorConfiguration(release.OperatorConfigurationDeps{
		Outbox: &store.PostgresDeliveryOutbox{DB: f.pool, RendersStartingOperations: true},
		Pool:   f.pool.Pool,
	})
}

func (f *rollbackFixture) pauseChange(t *testing.T, kind ports.DeliveryOperationKind, key string) release.ConfigurationRequest {
	t.Helper()
	configuration, err := ports.CanonicalPauseConfiguration(kind)
	if err != nil {
		t.Fatal(err)
	}
	return release.ConfigurationRequest{
		TenantID: doutTenant, ProjectID: f.project, Environment: rollbackEnvironment,
		Kind: kind, Configuration: configuration, IdempotencyKey: key, CorrelationID: "corr-" + key,
	}
}

func (f *rollbackFixture) pauseState(t *testing.T) ports.DeliveryPauseState {
	t.Helper()
	env, ok, err := (&store.PostgresDeliveryOutbox{DB: f.pool}).LiveEnvironment(asTenant(doutTenant), f.pool, doutTenant, f.project, rollbackEnvironment)
	if err != nil || !ok {
		t.Fatalf("read the environment: registered %v, %v", ok, err)
	}
	state, err := (&store.PostgresDeliveryOutbox{DB: f.pool}).PauseState(asTenant(doutTenant), f.pool, doutTenant, env.UID, "00000000-0000-0000-0000-000000000001")
	if err != nil {
		t.Fatalf("read the pause: %v", err)
	}
	return state
}

func TestDeliveryAPauseIsReadFromItsOperationsAndRefusedTwice(t *testing.T) {
	f := newRollbackFixture(t, "request")
	f.deployed(t, "v1", ports.DeliveryTransitionSucceeded)
	configs := f.configurations()

	if got := f.pauseState(t); got.Requested || got.Effective {
		t.Fatalf("an environment never paused reads %+v", got)
	}
	if _, err := configs.Request(asTenant(doutTenant), f.pauseChange(t, ports.DeliveryOperationResume, "resume-0")); err == nil {
		t.Fatal("a resume of a running environment was asked for")
	} else if code, _ := refusalCode(t, err); code != loopruntimeerrors.ErrEnvironmentNotPaused.Code {
		t.Fatalf("a resume of a running environment answered %s, want %s", code, loopruntimeerrors.ErrEnvironmentNotPaused.Code)
	}

	pause, err := configs.Request(asTenant(doutTenant), f.pauseChange(t, ports.DeliveryOperationPause, "pause-1"))
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if pause.Outcome == ports.DeliveryRequestReplayed || pause.OperationID == "" {
		t.Fatalf("the first pause = %+v, want a new operation", pause)
	}
	if got := f.pauseState(t); !got.Requested || got.Effective {
		t.Fatalf("after the pause was asked for the environment reads %+v, want requested and not effective", got)
	}

	again, err := configs.Request(asTenant(doutTenant), f.pauseChange(t, ports.DeliveryOperationPause, "pause-1"))
	if err != nil {
		t.Fatalf("the same pause sent again: %v", err)
	}
	if again.OperationID != pause.OperationID || again.Outcome != ports.DeliveryRequestReplayed {
		t.Fatalf("the same pause sent again = %+v, want a replay of %s", again, pause.OperationID)
	}

	if _, err := configs.Request(asTenant(doutTenant), f.pauseChange(t, ports.DeliveryOperationPause, "pause-2")); err == nil {
		t.Fatal("a second pause under a new key was asked for")
	} else if code, _ := refusalCode(t, err); code != loopruntimeerrors.ErrEnvironmentAlreadyPaused.Code {
		t.Fatalf("a second pause answered %s, want %s", code, loopruntimeerrors.ErrEnvironmentAlreadyPaused.Code)
	}

	resume, err := configs.Request(asTenant(doutTenant), f.pauseChange(t, ports.DeliveryOperationResume, "resume-1"))
	if err != nil {
		t.Fatalf("resume while the pause is under way: %v", err)
	}
	if resume.OperationID == pause.OperationID {
		t.Fatal("the resume named the pause's operation")
	}
	if got := f.pauseState(t); got.Requested {
		t.Fatalf("after the resume was asked for the environment reads %+v, want not requested", got)
	}
}

func TestDeliveryAPauseOfAnEnvironmentNotRegisteredIsRefused(t *testing.T) {
	f := newRollbackFixture(t, "request")
	req := f.pauseChange(t, ports.DeliveryOperationPause, "pause-nowhere")
	req.Environment = "nowhere"
	if _, err := f.configurations().Request(asTenant(doutTenant), req); err == nil {
		t.Fatal("a pause of an environment not registered for delivery was asked for")
	} else if code, _ := refusalCode(t, err); code != loopruntimeerrors.ErrPauseNotSupportedOnCell.Code {
		t.Fatalf("answered %s, want %s", code, loopruntimeerrors.ErrPauseNotSupportedOnCell.Code)
	}
}
