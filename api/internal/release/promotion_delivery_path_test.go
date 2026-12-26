// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// fakeOperatorPromotion answers which path a promote takes and records the promotes it was
// handed.
type fakeOperatorPromotion struct {
	byOperator bool
	pathErr    error
	promoted   []PromotionRequest
	source     *db.Release
}

func (f *fakeOperatorPromotion) ByOperator(context.Context, string, string, string, string) (bool, error) {
	return f.byOperator, f.pathErr
}

func (f *fakeOperatorPromotion) Promote(_ context.Context, req PromotionRequest, source *db.Release) (OperatorPromotion, error) {
	f.promoted = append(f.promoted, req)
	f.source = source
	return OperatorPromotion{
		Release: &db.Release{ID: "rel-target", BuildID: source.BuildID, TenantID: req.TenantID, ProjectID: req.ProjectID,
			Environment: req.ToEnv, Status: string(statemachine.ReleaseReady), Apps: source.Apps},
		Answer: DeployAnswer{EnvironmentUID: "uid-target", ReleaseID: "rel-target", Revision: 1},
	}, nil
}

type promotionPathFixture struct {
	releases *fakePromotionReleaseStore
	renderer *fakeReleaseRenderer
	pusher   *fakePromotionGitPusher
	sync     *fakePromotionSyncClient
	targets  *fakePromotionEnvTargetStore
	operator *fakeOperatorPromotion
	orch     *PromotionOrchestrator
}

func newPromotionPathFixture(operator *fakeOperatorPromotion) promotionPathFixture {
	f := promotionPathFixture{
		releases: newFakePromotionReleaseStore(),
		renderer: &fakeReleaseRenderer{},
		pusher:   &fakePromotionGitPusher{},
		sync:     &fakePromotionSyncClient{},
		targets:  newFakePromotionEnvTargetStore(),
		operator: operator,
	}
	source := &db.Release{ID: "rel-src", BuildID: "build-1", TenantID: "tn-1", ProjectID: "proj-1",
		Environment: "staging", Status: string(statemachine.ReleaseActive),
		Apps: json.RawMessage(`[{"name":"api","type":"server"}]`)}
	f.releases.releases[source.ID] = source
	f.releases.activeByEnv["tn-1-proj-1-staging"] = source
	deps := PromotionOrchestratorDeps{
		Releases: f.releases, EnvTargets: f.targets, Renderer: f.renderer, GitPusher: f.pusher, Sync: f.sync,
		Locker: &fakePromotionLocker{}, BaseDomain: "dev.getloopscale.com", Logger: slog.Default(),
	}
	if operator != nil {
		deps.Operator = operator
	}
	f.orch = NewPromotionOrchestrator(deps)
	return f
}

func (f promotionPathFixture) promote() (*PromotionResult, error) {
	return f.orch.Promote(context.Background(), PromotionRequest{TenantID: "tn-1", ProjectID: "proj-1",
		ProjectName: "my-api", FromEnv: "staging", ToEnv: "production", CorrelationID: "corr-1", UserID: "user-1"})
}

// A promote between two environments the cell operator delivers goes through the outbox and
// never through GitOps: nothing is rendered for a push, pushed, synced or recorded by the
// GitOps path.
func TestPromoteBetweenOperatorEnvironmentsNeverTakesGitOps(t *testing.T) {
	f := newPromotionPathFixture(&fakeOperatorPromotion{byOperator: true})
	got, err := f.promote()
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if len(f.operator.promoted) != 1 || f.operator.source == nil || f.operator.source.ID != "rel-src" {
		t.Fatalf("operator promotes %+v of %+v, want one of rel-src", f.operator.promoted, f.operator.source)
	}
	if f.pusher.pushed || f.sync.synced || f.renderer.rendered != nil || len(f.releases.created) != 0 || len(f.targets.desired) != 0 {
		t.Errorf("the GitOps path ran: pushed %v, synced %v, rendered %v, created %d, desired %v",
			f.pusher.pushed, f.sync.synced, f.renderer.rendered != nil, len(f.releases.created), f.targets.desired)
	}
	if got.NewRelease == nil || got.NewRelease.ID != "rel-target" || got.NewRelease.Environment != "production" {
		t.Errorf("new release = %+v, want the operator's rel-target in production", got.NewRelease)
	}
	if got.SourceRelease == nil || got.SourceRelease.ID != "rel-src" {
		t.Errorf("source release = %+v, want rel-src", got.SourceRelease)
	}
}

// A promote between two GitOps environments is what it was: rendered, pushed and synced.
func TestPromoteBetweenGitOpsEnvironmentsTakesGitOps(t *testing.T) {
	for name, operator := range map[string]*fakeOperatorPromotion{
		"operator wired": {byOperator: false},
		"no operator":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newPromotionPathFixture(operator)
			if _, err := f.promote(); err != nil {
				t.Fatalf("promote: %v", err)
			}
			if operator != nil && len(operator.promoted) != 0 {
				t.Errorf("the operator promoted %+v", operator.promoted)
			}
			if !f.pusher.pushed || !f.sync.synced || len(f.releases.created) != 1 {
				t.Errorf("GitOps path: pushed %v, synced %v, created %d", f.pusher.pushed, f.sync.synced, len(f.releases.created))
			}
		})
	}
}

// A promote whose path cannot be told stops before anything is rendered, recorded or pushed.
func TestPromoteWhosePathIsRefusedChangesNothing(t *testing.T) {
	f := newPromotionPathFixture(&fakeOperatorPromotion{pathErr: loopruntimeerrors.ErrPromoteAcrossDeliveryPaths})
	_, err := f.promote()
	if !errors.Is(err, loopruntimeerrors.ErrPromoteAcrossDeliveryPaths) {
		t.Fatalf("err = %v, want PROMOTE_ACROSS_DELIVERY_PATHS", err)
	}
	if f.pusher.pushed || f.renderer.rendered != nil || len(f.releases.created) != 0 || len(f.operator.promoted) != 0 {
		t.Errorf("a refused promote acted: pushed %v, rendered %v, created %d, operator %d",
			f.pusher.pushed, f.renderer.rendered != nil, len(f.releases.created), len(f.operator.promoted))
	}
}

// liveEnvironments answers the registrations of a fixed set of environments.
type liveEnvironments struct {
	registered map[string]ports.DeliveryEnvironment
	err        error
}

func (l *liveEnvironments) LiveEnvironment(_ context.Context, _ db.DBTX, _, _, environment string) (ports.DeliveryEnvironment, bool, error) {
	env, ok := l.registered[environment]
	return env, ok, l.err
}

func (l *liveEnvironments) RequestOperation(context.Context, *db.PgxTxAdapter, ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error) {
	return ports.DeliveryRequestAnswer{}, errors.New("liveEnvironments: no operation in these tests")
}

func (l *liveEnvironments) ReleaseHasDeliveryOperation(context.Context, string, string) (bool, error) {
	return false, errors.New("liveEnvironments: no release in these tests")
}

// The path of a promote is the operator's when both environments are registered for
// delivery and GitOps when neither is. One registered and the other not is a broken
// placement, refused in both directions with its own code.
func TestPromotePathFollowsTheRegistrationOfBothEnvironments(t *testing.T) {
	staging := ports.DeliveryEnvironment{UID: "uid-staging", Environment: "staging", CellID: "cell-1"}
	production := ports.DeliveryEnvironment{UID: "uid-production", Environment: "production", CellID: "cell-1"}
	for _, tc := range []struct {
		name       string
		registered []ports.DeliveryEnvironment
		byOperator bool
		refused    bool
	}{
		{name: "both registered", registered: []ports.DeliveryEnvironment{staging, production}, byOperator: true},
		{name: "neither registered"},
		{name: "source by operator, target by GitOps", registered: []ports.DeliveryEnvironment{staging}, refused: true},
		{name: "source by GitOps, target by operator", registered: []ports.DeliveryEnvironment{production}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := &liveEnvironments{registered: map[string]ports.DeliveryEnvironment{}}
			for _, env := range tc.registered {
				live.registered[env.Environment] = env
			}
			p := NewOperatorPromote(OperatorPromoteDeps{Outbox: live})
			got, err := p.ByOperator(context.Background(), "tn-1", "proj-1", "staging", "production")
			if tc.refused {
				if !errors.Is(err, loopruntimeerrors.ErrPromoteAcrossDeliveryPaths) {
					t.Fatalf("err = %v, want PROMOTE_ACROSS_DELIVERY_PATHS", err)
				}
				return
			}
			if err != nil || got != tc.byOperator {
				t.Fatalf("ByOperator = %v, %v, want %v", got, err, tc.byOperator)
			}
		})
	}
}

// A registration that cannot be read stops the promote: it is never guessed as GitOps.
func TestPromotePathThatCannotBeReadIsAnError(t *testing.T) {
	read := errors.New("connection reset")
	p := NewOperatorPromote(OperatorPromoteDeps{Outbox: &liveEnvironments{err: read}})
	if _, err := p.ByOperator(context.Background(), "tn-1", "proj-1", "staging", "production"); !errors.Is(err, read) {
		t.Fatalf("err = %v, want the read's error", err)
	}
}
