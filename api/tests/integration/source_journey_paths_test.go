// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/builds/buildshttp"
	"github.com/getloopscale/loop-runtime/api/internal/builds/imagecheck"
	loopruntimedb "github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/github"
	"github.com/getloopscale/loop-runtime/api/internal/github/webhook"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/preview"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/source/sourcehttp"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// The other ways a build reaches a source, on the same pieces as
// TestASourceTravelsFromUploadToTheRenderedCloneStep: a redeploy through the
// HTTP route, a build that reuses the signed images of its commit and one that
// rebuilds them from the source once the registry lost them, and a preview of
// a pull request whose source comes from GitHub.

// journeyRig is one API process: its pools, stores and orchestrator.
type journeyRig struct {
	tenant    string
	ctx       context.Context
	adapter   *loopruntimedb.PgxAdapter
	sources   *store.PostgresSourceArchiveStore
	workflows *capturedWorkflows
	orch      *builds.BuildOrchestrator
}

// newJourneyRig wires the orchestrator on the request pool. With a registry it
// also reuses signed images, read through the same pool, as main wires it.
func newJourneyRig(t *testing.T, tenant string, registry builds.ImageRegistry) *journeyRig {
	t.Helper()
	adapter := tenantScopedRequestPool(t, 4)
	r := &journeyRig{
		tenant: tenant, ctx: dbtx.WithTenantScope(context.Background(), tenant), adapter: adapter,
		sources: &store.PostgresSourceArchiveStore{DB: adapter}, workflows: &capturedWorkflows{},
	}
	deps := builds.BuildOrchestratorDeps{
		RegistryURL: "registry.test/tenants",
		// Production ensures the project row, which gives the build its project id.
		ProjectStore:   &store.PostgresProjectStore{DB: adapter},
		BuildRegistry:  allowingBuildRegistry{},
		Sources:        r.sources,
		BuildStore:     store.NewBuildStoreSqlc(adapter),
		ReleaseStore:   store.NewReleaseStoreSqlc(adapter),
		EnvTargetStore: store.NewPostgresEnvironmentTargetStore(adapter, adapter),
		EventStore:     store.NewPostgresEventStore(adapter, adapter),
		Workflow:       r.workflows,
		Sync:           &fakeSyncClient{},
		Locker:         &lock.PoolEnvironmentLocker{Pool: adapter.Pool},
		GitOps:         &fakeGitOpsPusher{},
	}
	if registry != nil {
		deps.SignedImages = store.NewAppAttestationStoreSqlc(adapter)
		deps.ImageRegistry = registry
	}
	r.orch = builds.NewBuildOrchestrator(deps)
	return r
}

// cloneOf runs the clone step of the last submitted workflow and fails unless
// it prepared the uploaded project.
func (r *journeyRig) cloneOf(t *testing.T, objects *dirObjects) {
	t.Helper()
	run := runCloneStep(t, renderedCloneScript(t), sourceUnpackBinary(t), objects,
		taskArguments(t, renderedWorkflow(t, r.workflows.last(t)), "clone-repo"))
	if run.err != nil {
		t.Fatalf("clone step: %v\n%s", run.err, run.out)
	}
	assertJourneyProject(t, run.workspace)
}

// finish marks every build of the tenant as SUCCEEDED, as a retained build
// is, so a redeploy is not refused as in progress.
func (r *journeyRig) finish(t *testing.T) {
	t.Helper()
	finishBuilds(t, r.tenant)
}

func postBuild(t *testing.T, h *buildshttp.BuildHandler, tenant string, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/builds", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	user := routestest.DefaultUserContext()
	user.TenantID = tenant
	rec := httptest.NewRecorder()
	h.Create(rec, routestest.WithAuth(req.WithContext(dbtx.WithTenantScope(req.Context(), tenant)), user))
	var answer map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &answer)
	return rec.Code, answer
}

func forgetAttestations(t *testing.T, tenants ...string) {
	t.Helper()
	for _, tenant := range tenants {
		if _, err := workerPool(t).Exec(context.Background(), "DELETE FROM release_app_attestations WHERE tenant_id = $1", tenant); err != nil {
			t.Fatalf("forget attestations: %v", err)
		}
	}
}

func journeyCleanup(t *testing.T, owner, acct, tenant, other string) {
	t.Helper()
	seed := openSeed(t)
	forgetAttestations(t, tenant, other)
	forgetBuilds(t, tenant, other)
	projectCapSeed(t, seed, owner, acct, tenant, other, "starter")
	// The project the journeys deploy exists, as it does before any deploy or preview: the
	// build is recorded under its id, which names the image repositories.
	if _, err := seed.Exec(`INSERT INTO projects (id, tenant_id, name, created_by) VALUES ('proj-' || substr(md5($1), 1, 8), $1, 'shop', $2)`,
		tenant, owner); err != nil {
		t.Fatalf("seed the project shop of %s: %v", tenant, err)
	}
	t.Cleanup(func() {
		forgetAttestations(t, tenant, other)
		forgetBuilds(t, tenant, other)
		projectCapCleanup(t, seed, owner)
		forgetSources(t, tenant, other)
	})
}

func TestARedeployThroughTheRouteBuildsTheSourceOfTheBuildItNames(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	const owner, acct, tenant, other = "source-redeploy-uid", "acct-source-redeploy", "tn-source-redeploy-a", "tn-source-redeploy-b"
	journeyCleanup(t, owner, acct, tenant, other)
	r := newJourneyRig(t, tenant, nil)
	objects := &dirObjects{root: t.TempDir()}
	h := buildshttp.NewBuildHandler(&buildsadapter.BuildOrchestratorAdapter{Orch: r.orch, BuildStore: store.NewBuildStoreSqlc(r.adapter)}, slog.Default())

	answer := uploadAs(t, sourcehttp.NewSourceHandler(objects, r.sources), tenant, strings.Repeat("d0", 20))
	code, first := postBuild(t, h, tenant, map[string]any{
		"project_id": "shop", "environment": "production", "commit_sha": answer.CommitSHA,
		"apps": []map[string]any{{"name": "web", "type": "server", "port": 3000, "runtime": "node"}},
	})
	if code != http.StatusAccepted {
		t.Fatalf("first build: %d %v", code, first)
	}
	firstID, _ := first["build_id"].(string)

	// Long after, past the collector's window: the source stays because the
	// retained build references it.
	r.finish(t)
	collector := &sourcearchive.Collector{
		Store: &store.PostgresSourceArchiveStore{DB: &loopruntimedb.PgxAdapter{Pool: workerPool(t)}}, Objects: objects,
		Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour, Now: laterBy(60 * 24 * time.Hour),
	}
	if _, err := collector.RunOnce(context.Background()); err != nil {
		t.Fatalf("collector: %v", err)
	}

	// The body names only the build: project, environment, commit and apps
	// come from it.
	code, again := postBuild(t, h, tenant, map[string]any{"redeploy_of": firstID})
	if code != http.StatusAccepted {
		t.Fatalf("redeploy_of %s: %d %v", firstID, code, again)
	}
	spec := r.workflows.last(t)
	if spec.BuildID == firstID || spec.CommitSHA != answer.CommitSHA || spec.SourceDigest != answer.SourceDigest || spec.SourceSize != answer.SourceSize {
		t.Fatalf("the redeploy submitted build %s of %s with %s (%d bytes); want a new build of %s with %s (%d bytes)",
			spec.BuildID, spec.CommitSHA, spec.SourceDigest, spec.SourceSize, answer.CommitSHA, answer.SourceDigest, answer.SourceSize)
	}
	r.cloneOf(t, objects)

	// Another tenant cannot redeploy this tenant's build.
	if code, body := postBuild(t, h, other, map[string]any{"redeploy_of": firstID}); code == http.StatusAccepted {
		t.Fatalf("another tenant redeployed this tenant's build: %v", body)
	}
}

// registryHolding answers DescribeImages as the tenant registry does: the image
// is there, or ImageNotFoundException.
type registryHolding struct {
	imagecheck.RegistryAPI
	holds bool
}

func (r *registryHolding) DescribeImages(context.Context, *ecr.DescribeImagesInput, ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	if !r.holds {
		return nil, &ecrtypes.ImageNotFoundException{Message: new("not found")}
	}
	return &ecr.DescribeImagesOutput{}, nil
}

func TestABuildReusesTheSignedImagesOfItsCommitAndRebuildsThemFromTheSourceOnceLost(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	const owner, acct, tenant, other = "source-reuse-uid", "acct-source-reuse", "tn-source-reuse-a", "tn-source-reuse-b"
	journeyCleanup(t, owner, acct, tenant, other)
	registry := &registryHolding{holds: true}
	signed := &imagecheck.PresentImages{
		RegistryURL: "registry.test/tenants",
		RegistryFor: func(asked string) imagecheck.ECR {
			if asked != tenant {
				t.Errorf("the reuse check asked for a registry of tenant %q, want %q", asked, tenant)
			}
			return imagecheck.ECR{API: registry}
		},
	}
	r := newJourneyRig(t, tenant, signed)
	objects := &dirObjects{root: t.TempDir()}

	answer := uploadAs(t, sourcehttp.NewSourceHandler(objects, r.sources), tenant, strings.Repeat("e0", 20))
	submit := func(rig *journeyRig) deploycontracts.WorkflowSpec {
		t.Helper()
		if _, err := rig.orch.SubmitBuild(rig.ctx, deploycontracts.SubmitBuildRequest{
			TenantID: tenant, ProjectID: "shop", Environment: "production", CommitSHA: answer.CommitSHA,
			Apps: journeyApps(), CreatedBy: owner,
		}); err != nil {
			t.Fatalf("SubmitBuild: %v", err)
		}
		return rig.workflows.last(t)
	}
	first := submit(r)
	if first.Plan.Apps[0].ReusedDigest != "" {
		t.Fatalf("the first build of a commit reused %s", first.Plan.Apps[0].ReusedDigest)
	}

	// The first build released a signed image of web.
	r.finish(t)
	const digest = "sha256:" + "ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12"
	worker := workerPool(t)
	for _, q := range []string{
		`INSERT INTO releases (id, build_id, tenant_id, project_id, environment, status, correlation_id, created_by, cell_id)
			VALUES ('rel-source-reuse', $1, $2, 'shop', 'production', 'SUPERSEDED', 'corr', 'user', 'cell-0')`,
		`INSERT INTO release_app_attestations (id, release_id, tenant_id, app_name, image_digest, image_signature, signed_at, sbom_format, sbom_component_count, cell_id, created_at)
			SELECT 'raa-source-reuse', 'rel-source-reuse', $2, 'web', '` + digest + `', 'sig', now(), 'cyclonedx-json', 3, 'cell-0', now() WHERE $1 <> ''`,
	} {
		if _, err := worker.Exec(context.Background(), q, first.BuildID, tenant); err != nil {
			t.Fatalf("seed the signed image: %v", err)
		}
	}

	// Every app has a signed image the registry holds: nothing is built.
	reused := submit(r)
	if reused.Plan.Apps[0].ReusedDigest != digest {
		t.Fatalf("the build of a signed commit planned %q, want the signed %s", reused.Plan.Apps[0].ReusedDigest, digest)
	}
	// It still fetches and verifies its source: the clone step is what a redeploy logs,
	// and it opens the archive the build names, digest and size checked.
	if reused.SourceDigest != answer.SourceDigest || reused.SourceSize != answer.SourceSize {
		t.Fatalf("the reusing build names source %s (%d bytes), want the upload's %s (%d bytes)",
			reused.SourceDigest, reused.SourceSize, answer.SourceDigest, answer.SourceSize)
	}
	cloned := false
	for _, task := range dagTasks(t, renderedWorkflow(t, reused)) {
		if strings.Contains(task.Name, "build") || strings.Contains(task.Name, "push") || strings.Contains(task.Name, "install") {
			t.Errorf("a build that reuses every image runs %s", task.Name)
		}
		cloned = cloned || task.Name == "clone-repo"
	}
	if !cloned {
		t.Fatal("a build that reuses every image does not run clone-repo")
	}
	r.cloneOf(t, objects)
	r.finish(t)

	// The registry lost the image, and the API restarted: a new process
	// rebuilds web from the source the retained builds still reference.
	registry.holds = false
	restarted := newJourneyRig(t, tenant, signed)
	rebuilt := submit(restarted)
	if rebuilt.Plan.Apps[0].ReusedDigest != "" || rebuilt.SourceDigest != answer.SourceDigest {
		t.Fatalf("after the registry lost the image the build reused %q from %s; want web rebuilt from %s",
			rebuilt.Plan.Apps[0].ReusedDigest, rebuilt.SourceDigest, answer.SourceDigest)
	}
	restarted.cloneOf(t, objects)
}

// githubServer answers the two calls a preview makes to GitHub: an
// installation token, and the tarball of the pull request's head commit, whose
// entries sit under one "<owner>-<repo>-<sha>/" directory as GitHub's do.
func githubServer(t *testing.T, commit string, files map[string]string) *httptest.Server {
	t.Helper()
	var tarball bytes.Buffer
	gz := gzip.NewWriter(&tarball)
	tw := tar.NewWriter(gz)
	root := "acme-shop-" + commit[:7] + "/"
	if err := tw.WriteHeader(&tar.Header{Name: root, Mode: 0o755, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: root + name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_journey","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/shop/tarball/"+commit:
			_, _ = w.Write(tarball.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type linkedRepo struct{ repo *github.ConnectedRepo }

func (l linkedRepo) GetByRepo(context.Context, string) (*github.ConnectedRepo, error) {
	return l.repo, nil
}

func TestAPreviewBuildsTheSourceOfItsPullRequest(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	const owner, acct, tenant, other = "source-preview-uid", "acct-source-preview", "tn-source-preview-a", "tn-source-preview-b"
	journeyCleanup(t, owner, acct, tenant, other)
	t.Cleanup(func() {
		if _, err := workerPool(t).Exec(context.Background(), "DELETE FROM preview_environments WHERE tenant_id = $1", tenant); err != nil {
			t.Errorf("forget previews: %v", err)
		}
	})
	r := newJourneyRig(t, tenant, nil)
	objects := &dirObjects{root: t.TempDir()}

	commit := strings.Repeat("f0", 20)
	files := map[string]string{"loopscale.yaml": "project: shop\napps:\n  web:\n    runtime: node\n    start: node server.js\n    port: 3000\n"}
	for name, body := range journeyFiles {
		files[name] = body
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	app, err := github.NewAppClient(4242, keyPEM, githubServer(t, commit, files).URL)
	if err != nil {
		t.Fatal(err)
	}
	deployer := github.NewAutoDeployer(github.AutoDeployConfig{
		AppClient: app, ObjectStore: objects, SourceArchives: r.sources, SourceBucket: journeyBucket, Logger: slog.Default(),
	})
	previews, err := preview.NewPreviewService(preview.PreviewServiceDeps{
		Store:  store.NewPostgresPreviewStore(r.adapter, r.adapter),
		Builds: r.orch, BaseDomain: "apps.test", Logger: slog.Default(),
	})
	if err != nil {
		t.Fatal(err)
	}
	prs := github.NewPreviewDeployer(previews, linkedRepo{&github.ConnectedRepo{TenantID: tenant, ProjectName: "shop", AutoDeploy: true}}, slog.Default()).
		WithBundlePreparer(deployer)

	var event webhook.PullRequestEvent
	event.Action, event.Number = "opened", 7
	event.PullRequest.Head.Ref, event.PullRequest.Head.SHA = "feature", commit
	event.Repository.FullName = "acme/shop"
	event.Installation.ID = 99
	if err := prs.HandlePR(r.ctx, event); err != nil {
		t.Fatalf("HandlePR: %v", err)
	}

	rec, err := r.sources.Lookup(r.ctx, tenant, commit)
	if err != nil || rec.Origin != sourcearchive.OriginGitHub || rec.CommitSHA != commit {
		t.Fatalf("the pull request's commit resolves to %+v, %v; want the GitHub source of %s", rec, err, commit)
	}
	spec := r.workflows.last(t)
	if spec.Environment != "preview-pr-7" || spec.CommitSHA != commit || spec.SourceDigest != rec.Digest || spec.SourceSize != rec.Size {
		t.Fatalf("the preview submitted %s of %s with %s (%d bytes); want preview-pr-7 of %s with %s (%d bytes)",
			spec.Environment, spec.CommitSHA, spec.SourceDigest, spec.SourceSize, commit, rec.Digest, rec.Size)
	}
	var linked string
	if err := workerPool(t).QueryRow(context.Background(),
		"SELECT coalesce(build_id, '') FROM preview_environments WHERE tenant_id = $1 AND pr_number = 7", tenant).Scan(&linked); err != nil || linked != spec.BuildID {
		t.Fatalf("the preview row links build %q (%v), want %s", linked, err, spec.BuildID)
	}
	run := runCloneStep(t, renderedCloneScript(t), sourceUnpackBinary(t), objects, taskArguments(t, renderedWorkflow(t, spec), "clone-repo"))
	if run.err != nil {
		t.Fatalf("clone step of the preview: %v\n%s", run.err, run.out)
	}
	assertJourneyProject(t, run.workspace)

	// The same commit from another tenant's repository does not resolve here.
	if _, err := r.sources.Lookup(dbtx.WithTenantScope(context.Background(), other), other, commit); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("another tenant resolved the preview's commit: %v", err)
	}
}

// resolvingRegistry runs between the two resolutions of a submission: after
// the first Lookup it runs afterFirst, and at the second it records whether
// the build row was already committed, as another session sees it.
type resolvingRegistry struct {
	sourcearchive.Registry
	t          *testing.T
	tenant     string
	lookups    int
	afterFirst func(sourcearchive.Record)
	rowsAtNext int
}

func (r *resolvingRegistry) Lookup(ctx context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	r.lookups++
	if r.lookups == 2 {
		if err := workerPool(r.t).QueryRow(context.Background(),
			`SELECT count(*) FROM builds WHERE tenant_id = $1`, r.tenant).Scan(&r.rowsAtNext); err != nil {
			r.t.Errorf("read the builds from another session: %v", err)
		}
	}
	rec, err := r.Registry.Lookup(ctx, tenantID, ref)
	if r.lookups == 1 && err == nil {
		r.afterFirst(rec)
	}
	return rec, err
}

// The collector's real QueueRemoval runs between the two resolutions of a
// submission, on PostgreSQL. The second resolution starts only once the build
// row is committed, which is what keeps an archive from the collector, and it
// finds the reference gone: the build fails and no workflow is submitted.
func TestASourceCollectedBetweenTheTwoResolutionsFailsTheBuildRecordedFirst(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	const owner, acct, tenant, other = "source-collect-submit-uid", "acct-source-collect-submit", "tn-source-collect-submit-a", "tn-source-collect-submit-b"
	journeyCleanup(t, owner, acct, tenant, other)
	r := newJourneyRig(t, tenant, nil)
	objects := &dirObjects{root: t.TempDir()}
	answer := uploadAs(t, sourcehttp.NewSourceHandler(objects, r.sources), tenant, strings.Repeat("e1", 20))
	collector := &store.PostgresSourceArchiveStore{DB: &loopruntimedb.PgxAdapter{Pool: workerPool(t)}}
	registry := &resolvingRegistry{Registry: r.sources, t: t, tenant: tenant, afterFirst: func(rec sourcearchive.Record) {
		ok, err := collector.QueueRemoval(context.Background(), sourcearchive.Stored{TenantID: tenant, Digest: rec.Digest}, unused())
		if err != nil || !ok {
			t.Errorf("QueueRemoval between the resolutions = %v, %v; want the archive collected", ok, err)
		}
	}}
	r.orch = builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		RegistryURL: "registry.test/tenants",
		// Production ensures the project row, which gives the build its project id.
		ProjectStore:   &store.PostgresProjectStore{DB: r.adapter},
		BuildRegistry:  allowingBuildRegistry{},
		Sources:        registry,
		BuildStore:     store.NewBuildStoreSqlc(r.adapter),
		ReleaseStore:   store.NewReleaseStoreSqlc(r.adapter),
		EnvTargetStore: store.NewPostgresEnvironmentTargetStore(r.adapter, r.adapter),
		EventStore:     store.NewPostgresEventStore(r.adapter, r.adapter),
		Workflow:       r.workflows,
		Sync:           &fakeSyncClient{},
		Locker:         &lock.PoolEnvironmentLocker{Pool: r.adapter.Pool},
		GitOps:         &fakeGitOpsPusher{},
	})

	_, err := r.orch.SubmitBuild(r.ctx, deploycontracts.SubmitBuildRequest{
		TenantID: tenant, ProjectID: "shop", Environment: "production", CommitSHA: answer.CommitSHA,
		Apps: journeyApps(), CreatedBy: owner,
	})

	if registry.lookups != 2 {
		t.Fatalf("the submission resolved its source %d times, want twice", registry.lookups)
	}
	if registry.rowsAtNext != 1 {
		t.Fatalf("another session saw %d build rows at the second resolution, want the committed one", registry.rowsAtNext)
	}
	if err == nil {
		t.Fatal("a build whose source was collected before its second resolution was submitted")
	}
	if len(r.workflows.specs) != 0 {
		t.Fatalf("%d workflows submitted for a source that is gone", len(r.workflows.specs))
	}
	var status string
	if err := workerPool(t).QueryRow(context.Background(), `SELECT status FROM builds WHERE tenant_id = $1`, tenant).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" {
		t.Fatalf("the build is %s, want FAILED", status)
	}
}
