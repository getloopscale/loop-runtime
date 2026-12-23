// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// shopBuilds holds the builds of project shop: the new one moved the app to
// another port and needs one more secret.
type shopBuilds struct{}

func (shopBuilds) GetByID(_ context.Context, id string) (*db.Build, error) {
	return &db.Build{ID: id, TenantID: "tn-1", ProjectID: "shop", ProjectRef: "proj-0a1b2c3d", Environment: "production", CommitSHA: "abc"}, nil
}

func (shopBuilds) GetBuildApps(_ context.Context, id string) ([]db.BuildAppSpec, error) {
	if id == "build-old" {
		return []db.BuildAppSpec{{Name: "web", Type: "server", Port: 8080, Replicas: 1, Secrets: []string{"API_KEY"}}}, nil
	}
	return []db.BuildAppSpec{{Name: "web", Type: "server", Port: 9090, Replicas: 1, Secrets: []string{"API_KEY", "QUEUE_URL"}}}, nil
}

// pushRecorder keeps every push to the GitOps repository, in order.
type pushRecorder struct {
	mu     sync.Mutex
	pushes []deploycontracts.GitOpsPushOpts
}

func (p *pushRecorder) Push(_ context.Context, opts deploycontracts.GitOpsPushOpts) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pushes = append(p.pushes, opts)
	return "sha", nil
}

func (p *pushRecorder) Remove(context.Context, deploycontracts.GitOpsRemoveOpts) (string, error) {
	return "", nil
}

// shopEnvironment is production of project shop: rel-new runs, rel-old ran
// before it. Scale and domain were set after rel-old, so its own commit in the
// GitOps repository has neither.
type shopEnvironment struct {
	orch     *RollbackOrchestrator
	releases *fakeRollbackReleaseStore
	pusher   *pushRecorder
	secrets  *orderedSecrets
}

func newShopEnvironment(t *testing.T, scale savedReplicas, domains activeDomains, sync deploycontracts.SyncClient) *shopEnvironment {
	t.Helper()
	release := func(id, build, digest string, status statemachine.State) *db.Release {
		apps, err := json.Marshal([]deploycontracts.AppRelease{{Name: "web", Type: "server", ImageDigestSHA256: digest}})
		if err != nil {
			t.Fatalf("marshal apps: %v", err)
		}
		return &db.Release{ID: id, BuildID: build, TenantID: "tn-1", ProjectID: "shop", Environment: "production",
			Status: string(status), GitCommit: "commit-" + id, Apps: apps}
	}
	rs := newFakeRollbackReleaseStore()
	current := release("rel-new", "build-new", jobDigest, statemachine.ReleaseActive)
	target := release("rel-old", "build-old", webDigest, statemachine.ReleaseSuperseded)
	rs.releases["rel-new"], rs.releases["rel-old"] = current, target
	rs.activeByEnv["tn-1-shop-production"] = current
	rs.previousByEnv["tn-1-shop-production"] = target

	pusher := &pushRecorder{}
	renderer := &scaling.ReleaseScaler{
		Builds: shopBuilds{}, Configs: scale, Domains: domains,
		Plans:  starterTenant{},
		Render: scaling.RenderSettings{RegistryURL: "registry.example.test", BaseDomain: "apps.example.test", ClusterIssuer: "issuer"},
	}
	secrets := &orderedSecrets{log: &stepLog{}, err: errors.New("the secret store is down")}
	return &shopEnvironment{releases: rs, pusher: pusher, secrets: secrets, orch: NewRollbackOrchestrator(RollbackOrchestratorDeps{
		Releases: rs, EnvTargets: newFakeRollbackEnvTargetStore(), Locker: &fakeRollbackLocker{}, Logger: slog.Default(),
		Delivery: NewContainerDeliveryActivator(ContainerDeliveryDeps{
			Sync: sync, GitOps: pusher, Locker: &fakeLockerContainer{}, Secrets: secrets,
		}),
		Renderer: renderer,
	})}
}

// deployed is what a deploy of one of shop's builds to production pushes, with
// the environment's domain and a scale of three.
func deployed(t *testing.T, releaseID, buildID, digest string, port int, secrets ...string) string {
	t.Helper()
	rendered, err := manifests.Render(manifests.RenderInput{
		Plan: "starter", AppRequestBodyLimit: 32 << 20,
		TenantID: "tn-1", ProjectID: "shop", Environment: "production", BuildID: buildID, ReleaseID: releaseID,
		BaseDomain: "apps.example.test", ClusterIssuerName: "issuer",
		Apps: []manifests.AppManifestInput{{
			Name: "web", Type: "server", Port: port, Replicas: 3, Secrets: secrets,
			ImageRef:      "registry.example.test/tn-1/proj-0a1b2c3d/web@" + digest,
			CustomDomains: []manifests.CustomDomainInput{{Domain: "www.customer.test", ID: "dom-production"}},
		}},
	})
	if err != nil {
		t.Fatalf("render the expected manifests: %v", err)
	}
	return rendered
}

// A rollback brings back what the older release runs (image, port, the names
// of its secrets) and leaves what belongs to the environment: the custom
// domain added and the scale saved after that release (#625).
func TestRollback_KeepsTheDomainAndTheScaleOfTheEnvironment(t *testing.T) {
	env := newShopEnvironment(t, savedReplicas{"production": 3}, activeDomains{"production": "www.customer.test"}, &fakeSyncContainer{})

	_, err := env.orch.Rollback(context.Background(), shopRollback)
	env.orch.Wait()

	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if len(env.pusher.pushes) != 1 {
		t.Fatalf("pushed %d times, want once: the first push has to be right, or the domain drops in between", len(env.pusher.pushes))
	}
	if got, want := env.pusher.pushes[0].Manifests, deployed(t, "rel-old", "build-old", webDigest, 8080, "API_KEY"); got != want {
		t.Errorf("rolled back manifests differ from a deploy of the older build\n--- rolled back\n%s\n--- deployed\n%s", got, want)
	}
}

// An abandoned rollback delivers the release kept active again, and that one
// may also be older than the domain.
func TestRollback_AbandonedKeepsTheDomainAndTheScaleOfTheEnvironment(t *testing.T) {
	sync := &fakeSyncContainer{waitErr: errors.New("sync lost"), statusSet: true}
	env := newShopEnvironment(t, savedReplicas{"production": 3}, activeDomains{"production": "www.customer.test"}, sync)

	_, err := env.orch.Rollback(context.Background(), shopRollback)
	env.orch.Wait()

	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if len(env.pusher.pushes) != 2 {
		t.Fatalf("pushed %d times, want the target and then the release kept active", len(env.pusher.pushes))
	}
	if got, want := env.pusher.pushes[1].Manifests, deployed(t, "rel-new", "build-new", jobDigest, 9090, "API_KEY", "QUEUE_URL"); got != want {
		t.Errorf("manifests of the release kept active differ from its deploy\n--- delivered\n%s\n--- deployed\n%s", got, want)
	}
}

// A release that cannot be rendered is refused before anything changes: the
// running release stays active and nothing is pushed.
func TestRollback_ARenderThatFailsChangesNothing(t *testing.T) {
	env := newShopEnvironment(t, savedReplicas{}, activeDomains{}, &fakeSyncContainer{})
	env.releases.releases["rel-old"].Apps = nil // no image digest recorded

	_, err := env.orch.Rollback(context.Background(), shopRollback)
	env.orch.Wait()

	// The caller reads what to do about it, not an internal error.
	var refusal *loopruntimeerrors.LoopRuntimeError
	if !errors.As(err, &refusal) || refusal.Code != loopruntimeerrors.ErrReleaseImageNotRecorded.Code {
		t.Fatalf("err = %v, want %s", err, loopruntimeerrors.ErrReleaseImageNotRecorded.Code)
	}
	for _, part := range []string{"rel-old", "web", "Deploy the version you want, or choose another release"} {
		if !strings.Contains(refusal.Message, part) {
			t.Errorf("message %q does not say %q", refusal.Message, part)
		}
	}
	if len(env.pusher.pushes) != 0 {
		t.Errorf("pushed %d times, want none", len(env.pusher.pushes))
	}
	if got := env.releases.status("rel-new"); got != string(statemachine.ReleaseActive) {
		t.Errorf("running release is %s, want ACTIVE", got)
	}
}

// A rollback is what brings an app back during an incident. Besides the
// database it uses the GitOps repository and the sync, as it always did: the
// secret store is down here, and no registry or build service is wired.
func TestRollback_CompletesWithTheSecretStoreRegistryAndBuildsDown(t *testing.T) {
	env := newShopEnvironment(t, savedReplicas{"production": 3}, activeDomains{"production": "www.customer.test"}, &fakeSyncContainer{})

	_, err := env.orch.Rollback(context.Background(), shopRollback)
	env.orch.Wait()

	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := env.releases.status("rel-old"); got != string(statemachine.ReleaseActive) {
		t.Errorf("target release is %s, want ACTIVE", got)
	}
	if env.secrets.called != 0 {
		t.Errorf("the rollback asked the secret store %d time(s), want none", env.secrets.called)
	}
}

// emptyBuilds is a build store whose builds list no apps.
type emptyBuilds struct{ shopBuilds }

func (emptyBuilds) GetBuildApps(context.Context, string) ([]db.BuildAppSpec, error) { return nil, nil }

// Manifests with no app in them would take down everything the environment runs.
func TestRollback_RefusesABuildThatListsNoApps(t *testing.T) {
	env := newShopEnvironment(t, savedReplicas{}, activeDomains{}, &fakeSyncContainer{})
	env.orch.deps.Renderer.(*scaling.ReleaseScaler).Builds = emptyBuilds{}

	_, err := env.orch.Rollback(context.Background(), shopRollback)
	env.orch.Wait()

	if err == nil || len(env.pusher.pushes) != 0 {
		t.Fatalf("err = %v with %d push(es), want a refusal and none", err, len(env.pusher.pushes))
	}
	if got := env.releases.status("rel-new"); got != string(statemachine.ReleaseActive) {
		t.Errorf("running release is %s, want ACTIVE", got)
	}
}

// starterTenant answers the plan of a tenant with no subscription.
type starterTenant struct{}

func (starterTenant) GetTenantPlan(context.Context, string) (string, error) { return "", nil }

// GetLimits answers every plan limit, the 32 MiB body cap among them (#678), as 32.
func (starterTenant) GetLimits(context.Context, string, string) (int, int, error) { return 32, 0, nil }
