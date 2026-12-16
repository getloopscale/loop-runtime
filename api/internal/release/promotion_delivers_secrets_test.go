// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// orderedResync records when the stored secrets of an environment are written
// to its cluster.
type orderedResync struct {
	log   *stepLog
	err   error
	asked []string
}

func (r *orderedResync) ResyncEnv(_ context.Context, tenantID, projectID, env string) error {
	r.asked = []string{tenantID, projectID, env}
	r.log.steps = append(r.log.steps, "secrets written")
	return r.err
}

// orderedPromotionPush records when the promoted manifests reach the repository.
type orderedPromotionPush struct{ log *stepLog }

func (p *orderedPromotionPush) Push(_ context.Context, _ deploycontracts.GitOpsPushOpts) (string, error) {
	p.log.steps = append(p.log.steps, "manifests pushed")
	return "target-commit", nil
}

// A secret set before its environment exists is stored and reaches no cluster,
// because there is no namespace to write it to. A promote that creates the
// environment has to write it and wait for it, as a deploy does, or the app
// starts without it (#618).
func TestPromote_DeliversTheTargetsSecretsBeforeItsManifests(t *testing.T) {
	// Arrange
	fixture, log := newPromoteTestFixture(), &stepLog{}
	resync, secrets := &orderedResync{log: log}, &orderedSecrets{log: log}
	fixture.orch.deps.SecretResync = resync
	fixture.orch.deps.Secrets = secrets
	fixture.orch.deps.GitPusher = &orderedPromotionPush{log: log}

	// Act
	if _, err := fixture.orch.Promote(context.Background(), fixture.req); err != nil {
		t.Fatalf("Promote: %v", err)
	}

	// Assert
	want := []string{"secrets written", "secrets confirmed in the cluster", "manifests pushed"}
	if !reflect.DeepEqual(log.steps, want) {
		t.Errorf("order = %v, want %v", log.steps, want)
	}
	target := []string{"tn-t21", "proj-t21", "production"}
	if !reflect.DeepEqual(resync.asked, target) || !reflect.DeepEqual(secrets.asked, target) {
		t.Errorf("wrote the secrets of %v and waited for those of %v, want %v for both", resync.asked, secrets.asked, target)
	}
}

func TestPromote_UndeliveredSecretsStopItBeforeAReleaseExists(t *testing.T) {
	// Arrange
	fixture, log := newPromoteTestFixture(), &stepLog{}
	fixture.orch.deps.Secrets = &orderedSecrets{log: log, err: &deploycontracts.SecretsNotDeliveredError{Store: "broker"}}
	fixture.orch.deps.GitPusher = &orderedPromotionPush{log: log}

	// Act
	_, err := fixture.orch.Promote(context.Background(), fixture.req)

	// Assert
	if !errors.Is(err, loopruntimeerrors.ErrSecretsBackendUnavailable) {
		t.Errorf("err = %v, want %s, which the API answers as 503", err, loopruntimeerrors.ErrSecretsBackendUnavailable.Code)
	}
	if len(fixture.rs.created) != 0 || !reflect.DeepEqual(log.steps, []string{"secrets confirmed in the cluster"}) {
		t.Errorf("releases created = %d, steps = %v: the promote went on without the secrets", len(fixture.rs.created), log.steps)
	}
}

// A secret that cannot be written is logged and does not stop the promote, as
// in a deploy: the others are written, and an app that declares the missing one
// does not start without it.
func TestPromote_AFailedSecretWriteDoesNotStopIt(t *testing.T) {
	fixture, log := newPromoteTestFixture(), &stepLog{}
	fixture.orch.deps.SecretResync = &orderedResync{log: log, err: errors.New("1/2 secrets failed to sync")}

	if _, err := fixture.orch.Promote(context.Background(), fixture.req); err != nil {
		t.Fatalf("Promote: %v", err)
	}
}
