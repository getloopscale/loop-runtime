// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
)

// sourceManifests are what the source release recorded when it was delivered to staging.
const sourceManifests = "kind: Deployment\nmetadata:\n  namespace: loop-runtime-tn-t21-proj-t21-staging\n"

const (
	webDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	jobDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// promotedBuild is the build both environments run: a server and a worker that
// declares a secret.
type promotedBuild struct{}

func (promotedBuild) GetByID(context.Context, string) (*db.Build, error) {
	return &db.Build{ID: "build-t21", TenantID: "tn-t21", ProjectID: "proj-t21", ProjectRef: "proj-0e1f2a3b", Environment: "staging", CommitSHA: "abc"}, nil
}

func (promotedBuild) GetBuildApps(context.Context, string) ([]db.BuildAppSpec, error) {
	return []db.BuildAppSpec{
		{Name: "web", Type: "server", Port: 8080, Replicas: 1},
		{Name: "jobs", Type: "worker", Replicas: 1, Secrets: []string{"QUEUE_URL"}},
	}, nil
}

// savedReplicas is the scale saved for "web", by environment.
type savedReplicas map[string]int32

func (s savedReplicas) GetByApp(_ context.Context, _, _, env, app string) (*store.ScalingConfig, error) {
	replicas, ok := s[env]
	if !ok || app != "web" {
		return nil, store.ErrScalingConfigNotFound
	}
	return &store.ScalingConfig{MinReplicas: replicas, MaxReplicas: replicas}, nil
}

// activeDomains is the custom domain of "web", by environment.
type activeDomains map[string]string

func (d activeDomains) ListActiveByApp(_ context.Context, _, _, app, env string) ([]ports.CustomDomain, error) {
	if d[env] == "" || app != "web" {
		return nil, nil
	}
	return []ports.CustomDomain{{ID: "dom-" + env, Domain: d[env], Status: "active"}}, nil
}

// promoteWith promotes staging to production with what each environment has,
// through the renderer the API is composed with, and returns what was pushed.
func promoteWith(t *testing.T, scale savedReplicas, domains activeDomains) (pushed deploycontracts.GitOpsPushOpts, created *db.Release) {
	t.Helper()
	fixture, pusher := newPromoteTestFixture(), &fakePromotionGitPusher{}
	digest := webDigest
	source := fixture.rs.activeByEnv["tn-t21-proj-t21-staging"]
	source.ImageDigest = &digest
	source.Apps, _ = json.Marshal([]deploycontracts.AppRelease{
		{Name: "web", Type: "server", ImageDigestSHA256: webDigest},
		{Name: "jobs", Type: "worker", ImageDigestSHA256: jobDigest},
	})
	source.Artifacts, _ = json.Marshal(map[string]string{"manifests": sourceManifests})
	fixture.orch.deps.GitPusher = pusher
	fixture.orch.deps.Renderer = &scaling.ReleaseScaler{
		Builds: promotedBuild{}, Configs: scale, Domains: domains,
		Plans: starterTenant{},
		Render: scaling.RenderSettings{
			RegistryURL: "registry.example.test", BaseDomain: "apps.example.test", ClusterIssuer: "issuer",
			PrometheusAddress: "http://prometheus:9090", ProgressiveDelivery: true,
		},
	}
	if _, err := fixture.orch.Promote(context.Background(), fixture.req); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	return pusher.lastOpts, fixture.rs.created[0]
}

// Nothing of the environment a release came from may reach the one it is
// promoted to: its Secrets, hosts, canary queries (#618), custom domains,
// certificates and scale (#621). Both environments have all of them here, and
// the result has to be exactly a deploy to the target.
func TestPromote_DeliversWhatADeployToTheTargetWould(t *testing.T) {
	// Act
	pushed, created := promoteWith(t,
		savedReplicas{"staging": 5, "production": 3},
		activeDomains{"staging": "staging.customer.test", "production": "www.customer.test"})

	// Assert
	want, err := manifests.Render(manifests.RenderInput{
		Plan: "starter", AppRequestBodyLimit: 32 << 20,
		TenantID: "tn-t21", ProjectID: "proj-t21", Environment: "production", BuildID: "build-t21", ReleaseID: created.ID,
		BaseDomain: "apps.example.test", ClusterIssuerName: "issuer", PrometheusAddress: "http://prometheus:9090", ProgressiveDelivery: true,
		Apps: []manifests.AppManifestInput{
			{Name: "web", Type: "server", Port: 8080, Replicas: 3, ImageRef: "registry.example.test/tn-t21/proj-0e1f2a3b/web@" + webDigest,
				CustomDomains: []manifests.CustomDomainInput{{Domain: "www.customer.test", ID: "dom-production"}}},
			{Name: "jobs", Type: "worker", Replicas: 1, Secrets: []string{"QUEUE_URL"}, ImageRef: "registry.example.test/tn-t21/proj-0e1f2a3b/jobs@" + jobDigest},
		},
	})
	if err != nil {
		t.Fatalf("render the expected manifests: %v", err)
	}
	if pushed.Manifests != want {
		t.Errorf("promoted manifests differ from a deploy to production\n--- promoted\n%s\n--- deployed\n%s", pushed.Manifests, want)
	}
	if strings.Contains(pushed.Manifests, "staging") {
		t.Error("the promoted manifests still name staging")
	}
	if pushed.Environment != "production" || pushed.ReleaseID != created.ID {
		t.Errorf("pushed to %s for release %s, want production and %s", pushed.Environment, pushed.ReleaseID, created.ID)
	}
}

// With nothing saved in the target, the build's own count applies, and the
// source's scale and domain still stay behind.
func TestPromote_ATargetWithoutScaleOrDomainGetsNoneOfTheSources(t *testing.T) {
	pushed, _ := promoteWith(t, savedReplicas{"staging": 5}, activeDomains{"staging": "staging.customer.test"})

	if strings.Contains(pushed.Manifests, "replicas: 5") || strings.Contains(pushed.Manifests, "customer.test") {
		t.Errorf("the source's scale or domain reached production:\n%s", pushed.Manifests)
	}
}

// The domain provisioner reads the image from the release's digest, and refuses
// a release without one (#622).
func TestPromote_TheNewReleaseKeepsTheImageDigest(t *testing.T) {
	_, created := promoteWith(t, savedReplicas{}, activeDomains{})

	if created.ImageDigest == nil || *created.ImageDigest != webDigest {
		t.Errorf("image digest = %v, want %s", created.ImageDigest, webDigest)
	}
}

// A release records the manifests it was delivered with, and a retry after a failed push
// delivers them again (BuildOrchestrator.RetryRelease). A promoted release's are the target's
// render, never the source's: a retry would otherwise deliver staging to production.
func TestPromote_RecordsTheTargetRenderInArtifacts(t *testing.T) {
	pushed, created := promoteWith(t, savedReplicas{}, activeDomains{})

	var artifacts map[string]string
	if err := json.Unmarshal(created.Artifacts, &artifacts); err != nil {
		t.Fatalf("decode the promoted release's artifacts %q: %v", created.Artifacts, err)
	}
	if artifacts["manifests"] != pushed.Manifests {
		t.Errorf("the promoted release records manifests that are not the ones pushed to production\n--- recorded\n%s\n--- pushed\n%s",
			artifacts["manifests"], pushed.Manifests)
	}
}
