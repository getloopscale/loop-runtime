// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	errorshttp "github.com/getloopscale/loop-runtime/pkg/errors/http"
)

// The outbox refuses every change to an environment whose deletion it recorded (LD040). A
// deploy or a rollback then answers 409 PROJECT_BEING_DELETED, which a client tells apart
// from a server error and does not repeat, with the outbox's cause kept for errors.Is.
func TestDeliveryRefusalOfAnEnvironmentBeingDeletedIsAConflict(t *testing.T) {
	refused := fmt.Errorf("request operation: %w", ports.ErrDeliveryEnvironmentDeleting)
	answers := map[string]error{
		"deploy":   deployRefusal(deploycontracts.ActivationBuild{ID: "bld-1", ProjectID: "proj-1", Environment: "production"}, refused),
		"rollback": operatorRollbackRefusal(RollbackRequest{ProjectID: "proj-1", Environment: "production"}, refused),
	}
	for name, err := range answers {
		if !errors.Is(err, loopruntimeerrors.ErrProjectBeingDeleted) || !errors.Is(err, ports.ErrDeliveryEnvironmentDeleting) {
			t.Errorf("%s: %v, want PROJECT_BEING_DELETED with the outbox's cause", name, err)
		}
		if got := errorshttp.Status(err); got != http.StatusConflict {
			t.Errorf("%s: status %d, want 409", name, got)
		}
		if _, ok := errorshttp.RetryAfterSeconds(err); ok {
			t.Errorf("%s: carries a Retry-After; the deletion does not end with the environment back", name)
		}
	}
}
