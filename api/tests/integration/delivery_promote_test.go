// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The promote of a release between two environments registered for delivery, against a real
// PostgreSQL. The target gets a revision of its own, rendered with the target's configuration,
// never the source's render (§3 of the operator plan); the source is left as it was.

// environmentRenders renders a release with the configuration of the environment it names,
// as scaling.ReleaseScaler does: here the two environments differ in their replicas and in
// the secrets their apps read.
type environmentRenders struct {
	mu       sync.Mutex
	byEnv    map[string]manifests.RenderInput
	rendered []string
}

func (r *environmentRenders) ReleaseRenderInput(_ context.Context, rel *db.Release) (manifests.RenderInput, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	in, ok := r.byEnv[rel.Environment]
	if !ok {
		return manifests.RenderInput{}, fmt.Errorf("environmentRenders: no configuration for %s", rel.Environment)
	}
	r.rendered = append(r.rendered, rel.Environment)
	in.BuildID, in.ReleaseID = rel.BuildID, rel.ID
	in.Apps = append([]manifests.AppManifestInput(nil), in.Apps...)
	return in, nil
}

// grantedHosts records the hosts a promote adds to the target's delivery record.
type grantedHosts struct {
	mu    sync.Mutex
	asked map[string][]ports.DeployedApp
}

func (g *grantedHosts) AuthorizeAppHosts(_ context.Context, _, _, envName string, apps []ports.DeployedApp) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.asked == nil {
		g.asked = map[string][]ports.DeployedApp{}
	}
	g.asked[envName] = append(g.asked[envName], apps...)
	return nil
}

type promoteFixture struct {
	deployFixture
	renders *environmentRenders
	hosts   *grantedHosts
	promote *release.OperatorPromote
}

func newPromoteFixture(t *testing.T, f deployFixture, project string) promoteFixture {
	t.Helper()
	renderOf := func(env string, replicas int, secrets []string) manifests.RenderInput {
		return manifests.RenderInput{
			TenantID: doutTenant, ProjectID: project, Environment: env,
			BaseDomain: "apps.example.com", ClusterIssuerName: "letsencrypt", Plan: "pro", AppRequestBodyLimit: 32 << 20,
			Apps: []manifests.AppManifestInput{{
				Name: "web", Type: manifests.ServiceTypeServer, Port: 8080, Replicas: replicas, Secrets: secrets,
				ImageRef: "registry.example/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			}},
		}
	}
	renders := &environmentRenders{byEnv: map[string]manifests.RenderInput{
		"staging":    renderOf("staging", 1, []string{"staging-db"}),
		"production": renderOf("production", 3, []string{"production-db"}),
	}}
	hosts := &grantedHosts{}
	return promoteFixture{
		deployFixture: f,
		renders:       renders,
		hosts:         hosts,
		promote: release.NewOperatorPromote(release.OperatorPromoteDeps{
			Reader:   f.pool,
			Outbox:   &store.PostgresDeliveryOutbox{DB: f.pool},
			Pool:     f.pool.Pool,
			Releases: store.NewReleaseStoreSqlc(f.pool),
			Renders:  renders,
			Hosts:    hosts,
		}),
	}
}

// activeSource deploys a build to staging through the outbox and marks its release ACTIVE, as
// the decision worker does once the cell certified it, and returns the release and the
// registration of staging.
func (f promoteFixture) activeSource(t *testing.T, project string) (*db.Release, ports.DeliveryEnvironment) {
	t.Helper()
	build, result := f.completedBuild(t, project, "staging")
	source := f.registered(t, build)
	answer, err := f.deploy.Deploy(asTenant(doutTenant), build, result)
	if err != nil {
		t.Fatalf("deploy staging: %v", err)
	}
	if _, err := f.admin.Exec(context.Background(), `UPDATE releases SET status = 'ACTIVE' WHERE id = $1`, answer.ReleaseID); err != nil {
		t.Fatalf("activate the source release: %v", err)
	}
	rel, err := store.NewReleaseStoreSqlc(f.pool).GetByIDForTenant(asTenant(doutTenant), doutTenant, answer.ReleaseID)
	if err != nil || rel == nil {
		t.Fatalf("read the source release: %v, %v", rel, err)
	}
	return rel, source
}

func (f promoteFixture) registeredTarget(t *testing.T, project string) ports.DeliveryEnvironment {
	t.Helper()
	env, err := f.outbox.RegisterEnvironment(asTenant(doutTenant), doutTenant, project, "production", "cell-1")
	if err != nil {
		t.Fatalf("register production: %v", err)
	}
	return env
}

func (f promoteFixture) revisionsOf(t *testing.T, env ports.DeliveryEnvironment) (count int, snapshots map[int64][]byte) {
	t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT revision, snapshot FROM delivery_revisions
		WHERE environment_uid = $1 ORDER BY revision`, env.UID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	snapshots = map[int64][]byte{}
	for rows.Next() {
		var rev int64
		var snap []byte
		if err := rows.Scan(&rev, &snap); err != nil {
			t.Fatal(err)
		}
		snapshots[rev] = snap
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return count, snapshots
}

// releaseStatusOf is the status of a release read back, or "missing".
func releaseStatusOf(r *db.Release) string {
	if r == nil {
		return "missing"
	}
	return r.Status
}

func promoteRequest(project string) release.PromotionRequest {
	return release.PromotionRequest{TenantID: doutTenant, ProjectID: project, ProjectName: project,
		FromEnv: "staging", ToEnv: "production", CorrelationID: "corr-promote-" + project, UserID: doutOwner}
}

// The promote records a revision of the target whose snapshot is the target's own render:
// production's replicas and secrets, not staging's. Its operation is a promote that names
// the source environment and the target's new release; the source keeps its one revision,
// byte for byte, and its release.
func TestOperatorPromoteRecordsTheTargetsOwnRender(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, df deployFixture) {
		f := newPromoteFixture(t, df, "shop")
		sourceRelease, source := f.activeSource(t, "shop")
		target := f.registeredTarget(t, "shop")
		_, sourceBefore := f.revisionsOf(t, source)

		byOperator, err := f.promote.ByOperator(asTenant(doutTenant), doutTenant, "shop", "staging", "production")
		if err != nil || !byOperator {
			t.Fatalf("ByOperator = %v, %v; want true", byOperator, err)
		}
		got, err := f.promote.Promote(asTenant(doutTenant), promoteRequest("shop"), sourceRelease)
		if err != nil {
			t.Fatalf("promote: %v", err)
		}
		if got.Release == nil || got.Release.Environment != "production" || got.Release.BuildID != sourceRelease.BuildID ||
			got.Release.ID == sourceRelease.ID || got.Release.Status != "READY" {
			t.Fatalf("target release is %s, want a new READY release of build %s in production", releaseStatusOf(got.Release), sourceRelease.BuildID)
		}

		want, err := manifests.RenderSnapshot(func() manifests.RenderInput {
			in := f.renders.byEnv["production"]
			in.BuildID, in.ReleaseID = sourceRelease.BuildID, got.Release.ID
			return in
		}())
		if err != nil {
			t.Fatal(err)
		}
		sourceRender, err := manifests.RenderSnapshot(func() manifests.RenderInput {
			in := f.renders.byEnv["staging"]
			in.BuildID, in.ReleaseID = sourceRelease.BuildID, got.Release.ID
			in.Environment = "production"
			return in
		}())
		if err != nil {
			t.Fatal(err)
		}
		if string(want) == string(sourceRender) {
			t.Fatal("the two environments render alike; the test cannot tell the target's render from the source's")
		}

		count, snapshots := f.revisionsOf(t, target)
		if count != 1 || got.Answer.Revision != 1 {
			t.Fatalf("target has %d revisions, answer revision %d; want one, revision 1", count, got.Answer.Revision)
		}
		if string(snapshots[1]) != string(want) {
			t.Errorf("the target's revision is not the target's render:\n got %s\nwant %s", snapshots[1], want)
		}
		if string(snapshots[1]) == string(sourceRender) {
			t.Error("the target's revision holds the source's configuration")
		}

		var kind, releaseID, sourceUID string
		if err := f.admin.QueryRow(context.Background(), `SELECT operation_kind, release_id, source_environment_uid::text
			FROM delivery_operations WHERE environment_uid = $1 AND revision = 1`, target.UID).Scan(&kind, &releaseID, &sourceUID); err != nil {
			t.Fatalf("target's operation: %v", err)
		}
		if kind != "promote" || releaseID != got.Release.ID || sourceUID != source.UID {
			t.Errorf("operation = %s of %s from %s, want promote of %s from %s", kind, releaseID, sourceUID, got.Release.ID, source.UID)
		}

		sourceCount, sourceAfter := f.revisionsOf(t, source)
		if sourceCount != len(sourceBefore) || string(sourceAfter[1]) != string(sourceBefore[1]) {
			t.Errorf("the source's revisions changed: %d before, %d after", len(sourceBefore), sourceCount)
		}
		after, err := store.NewReleaseStoreSqlc(f.pool).GetByIDForTenant(asTenant(doutTenant), doutTenant, sourceRelease.ID)
		if err != nil || after == nil || after.Status != "ACTIVE" || after.Environment != "staging" {
			t.Errorf("source release after the promote is %s (%v); want it ACTIVE in staging", releaseStatusOf(after), err)
		}
		recorded, err := store.NewReleaseStoreSqlc(f.pool).GetByIDForTenant(asTenant(doutTenant), doutTenant, got.Release.ID)
		if err != nil || recorded == nil {
			t.Fatalf("read the target release: %v, %v", recorded, err)
		}
		var artifacts struct {
			Manifests string `json:"manifests"`
		}
		wantText, err := manifests.Render(func() manifests.RenderInput {
			in := f.renders.byEnv["production"]
			in.BuildID, in.ReleaseID = sourceRelease.BuildID, got.Release.ID
			return in
		}())
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(recorded.Artifacts, &artifacts); err != nil || artifacts.Manifests != wantText {
			t.Errorf("the target release's artifacts are not the target's render (%v)", err)
		}
		if apps := f.hosts.asked["production"]; len(apps) != 1 || apps[0] != (ports.DeployedApp{Name: "web", Type: manifests.ServiceTypeServer}) {
			t.Errorf("hosts authorized for production = %+v, want the web server", f.hosts.asked)
		}
	})
}

// The release a promote records in the target follows the end of the promote's operation,
// as a deploy's does, and the release reaper never collects it while the operation runs: the
// end of the operation moves it.
//
// This test fails until the migration that treats a promote's release like a deploy's in the
// target lands (delivery_end_release and the release check of delivery_operations): until
// then nothing moves a promote's release.
func TestTheReleaseOfAnOperatorPromoteFollowsTheEndOfItsOperation(t *testing.T) {
	eachDeployPool(t, func(t *testing.T, df deployFixture) {
		f := newPromoteFixture(t, df, "shop")
		sourceRelease, _ := f.activeSource(t, "shop")
		target := f.registeredTarget(t, "shop")
		got, err := f.promote.Promote(asTenant(doutTenant), promoteRequest("shop"), sourceRelease)
		if err != nil {
			t.Fatalf("promote: %v", err)
		}

		future := time.Now().Add(time.Hour)
		stale, err := (&store.PostgresStaleScanner{DB: f.pool}).StaleReleaseRows(asTenant(doutTenant), "", future, future)
		if err != nil {
			t.Fatalf("stale releases: %v", err)
		}
		for _, r := range stale {
			if r.ID == got.Release.ID {
				t.Fatalf("the reaper collects the promote's release %s while its operation runs", r.ID)
			}
		}

		claims := f.claim(t, target.CellID)
		var ack bool
		for _, c := range claims {
			if c.EnvironmentUID == target.UID {
				f.acknowledge(t, ackOf(c, "uid-promoted", c.Revision))
				ack = true
			}
		}
		if !ack {
			t.Fatalf("no command of the target among the claims %+v", claims)
		}
		f.finish(t, finishing{env: target, operation: got.Answer.OperationID, transition: ports.DeliveryTransitionSucceeded})

		after, err := store.NewReleaseStoreSqlc(f.pool).GetByIDForTenant(asTenant(doutTenant), doutTenant, got.Release.ID)
		if err != nil || after == nil || after.Status != "ACTIVE" {
			t.Errorf("the promote's release after its operation succeeded is %s (%v); want ACTIVE", releaseStatusOf(after), err)
		}
		source, err := store.NewReleaseStoreSqlc(f.pool).GetByIDForTenant(asTenant(doutTenant), doutTenant, sourceRelease.ID)
		if err != nil || source == nil || source.Status != "ACTIVE" {
			t.Errorf("the source's release after the target's promote is %s (%v); want it still ACTIVE", releaseStatusOf(source), err)
		}
	})
}

// A promote between an environment registered for delivery and one that is not is refused
// with its own code, in both directions, and records nothing: no revision, no operation, no
// release.
func TestOperatorPromoteAcrossDeliveryPathsIsRefusedBothWays(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered string
	}{
		{name: "source by operator, target by GitOps", registered: "staging"},
		{name: "source by GitOps, target by operator", registered: "production"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachDeployPool(t, func(t *testing.T, df deployFixture) {
				f := newPromoteFixture(t, df, "shop")
				if _, err := f.outbox.RegisterEnvironment(asTenant(doutTenant), doutTenant, "shop", tc.registered, "cell-1"); err != nil {
					t.Fatalf("register %s: %v", tc.registered, err)
				}
				before := f.operationsOfTenant(t)
				_, err := f.promote.ByOperator(asTenant(doutTenant), doutTenant, "shop", "staging", "production")
				if !errors.Is(err, loopruntimeerrors.ErrPromoteAcrossDeliveryPaths) {
					t.Fatalf("ByOperator err = %v, want PROMOTE_ACROSS_DELIVERY_PATHS", err)
				}
				build, _ := f.completedBuild(t, "shop", "staging")
				source := &db.Release{ID: "rel-mixed-" + tc.registered, BuildID: build.ID, TenantID: doutTenant, ProjectID: "shop",
					Environment: "staging", Status: "ACTIVE"}
				if _, err := f.promote.Promote(asTenant(doutTenant), promoteRequest("shop"), source); !errors.Is(err, loopruntimeerrors.ErrPromoteAcrossDeliveryPaths) {
					t.Fatalf("Promote err = %v, want PROMOTE_ACROSS_DELIVERY_PATHS", err)
				}
				if after := f.operationsOfTenant(t); after != before {
					t.Errorf("operations of the tenant: %d before, %d after", before, after)
				}
				var releases int
				if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM releases
					WHERE tenant_id = $1 AND environment = 'production'`, doutTenant).Scan(&releases); err != nil {
					t.Fatal(err)
				}
				if releases != 0 {
					t.Errorf("%d releases recorded in production", releases)
				}
				if len(f.renders.rendered) != 0 {
					t.Errorf("rendered %v for a refused promote", f.renders.rendered)
				}
			})
		})
	}
}
