// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	forge "github.com/getloopscale/argo-workflows-go"
	"github.com/getloopscale/argo-workflows-go/model"
	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/api/internal/builds"
	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	loopruntimedb "github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/source/sourcehttp"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// The journey of a source, on the pieces production runs: the upload handler
// packs and records it in PostgreSQL and stores it in object storage, the
// orchestrator resolves it while it submits a real build, the workflow builder
// hands the clone step its parameters, and the clone step the chart renders
// runs with the real source-unpack. Only the object store (a directory) and
// the cluster (bash in place of the pod) stand in. The published runner image
// and a cluster run belong to the later phases that remove GitOps; this proves
// everything up to the image.
//
//	DATABASE_URL=<loop_runtime> LOOP_RUNTIME_WORKER_DATABASE_URL=<loop_runtime_worker> \
//	LOOP_RUNTIME_API_DATABASE_URL=<loop_runtime_api> go test ./tests/integration/ -run Source -v

const journeyBucket = "loop-runtime-builds"

var journeyFiles = map[string]string{
	"server.js":    "require('http').createServer((q, s) => s.end('ok')).listen(3000)\n",
	"package.json": `{"name":"shop","version":"1.0.0"}` + "\n",
	"lib/util.js":  "module.exports = {}\n",
}

// dirObjects is object storage in a directory: <root>/<bucket>/<key>. The
// clone step's build-object reads the same directory through objectsServer.
type dirObjects struct {
	root string
	mu   sync.Mutex
}

func (d *dirObjects) path(bucket, key string) string { return filepath.Join(d.root, bucket, key) }

func (d *dirObjects) Upload(_ context.Context, bucket, key string, data io.Reader) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	p := d.path(bucket, key)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return err
	}
	b, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}

func (d *dirObjects) Remove(_ context.Context, bucket, key string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.Remove(d.path(bucket, key)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ListPage returns, in lexical order, at most maxKeys keys of bucket under
// prefix that sort after startAfter, as S3's ListObjectsV2 does.
func (d *dirObjects) ListPage(ctx context.Context, bucket, prefix, startAfter string, maxKeys int) ([]string, error) {
	keys, err := d.list(ctx, bucket, prefix)
	if err != nil {
		return nil, err
	}
	sort.Strings(keys)
	page := make([]string, 0, maxKeys)
	for _, k := range keys {
		if k > startAfter && len(page) < maxKeys {
			page = append(page, k)
		}
	}
	return page, nil
}

// AbortUploads finds nothing to abort: a directory store writes each object
// whole, with no multipart upload left behind.
func (d *dirObjects) AbortUploads(context.Context, string, time.Time, func(string) bool) (int, error) {
	return 0, nil
}

// list returns the keys under prefix in bucket.
func (d *dirObjects) list(_ context.Context, bucket, prefix string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	base := filepath.Join(d.root, bucket)
	var keys []string
	err := filepath.WalkDir(base, func(p string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || e.IsDir() {
			return err
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return err
		}
		if key := filepath.ToSlash(rel); strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
		return nil
	})
	return keys, err
}

// read returns the bytes stored under key, or fails the test.
func (d *dirObjects) read(t *testing.T, bucket, key string) []byte {
	t.Helper()
	b, err := os.ReadFile(d.path(bucket, key))
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return b
}

// storedKey is the key of the object ref resolves to.
func storedKey(t *testing.T, sources sourcearchive.Registry, tenant, ref string) string {
	t.Helper()
	rec, err := sources.Lookup(context.Background(), tenant, ref)
	if err != nil {
		t.Fatalf("resolve %s of %s: %v", ref, tenant, err)
	}
	return sourcearchive.ObjectKey(tenant, rec.Digest, rec.ObjectID)
}

func (d *dirObjects) has(bucket, key string) bool {
	_, err := os.Stat(d.path(bucket, key))
	return err == nil
}

// apiRequestPool is the request pool as production builds it, over the API's
// own role (loop_runtime_api): tenant-scoped, under the grants the migrations
// gave that role.
func apiRequestPool(t *testing.T) *loopruntimedb.PgxAdapter {
	t.Helper()
	adapter, err := loopruntimedb.NewPool(context.Background(), dsnOrSkip(t, "LOOP_RUNTIME_API_DATABASE_URL"), loopruntimedb.PoolConfig{
		MaxConns: 4, HealthCheckPeriod: time.Minute, MaxConnLifetime: time.Hour, MaxConnIdleTime: time.Hour,
		ConnectTimeout: 10 * time.Second, StatementTimeout: "30000", TenantScoped: true,
	})
	if err != nil {
		t.Fatalf("open the API request pool: %v", err)
	}
	t.Cleanup(adapter.Close)
	return adapter
}

// sameSizeOtherArchive is a valid tar.gz of another tree, exactly size bytes
// long: the gzip header's comment takes up the difference.
func sameSizeOtherArchive(t *testing.T, size int) []byte {
	t.Helper()
	pack := func(comment string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		gz.Comment = comment
		tw := tar.NewWriter(gz)
		body := "module.exports = 'not the uploaded project'\n"
		if err := tw.WriteHeader(&tar.Header{Name: "server.js", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	// A comment adds its bytes and a terminating zero to the header.
	pad := size - len(pack("")) - 1
	if pad < 0 {
		t.Fatalf("the other tree packs to more than %d bytes", size)
	}
	out := pack(strings.Repeat("x", pad))
	if len(out) != size {
		t.Fatalf("the other archive is %d bytes, want %d", len(out), size)
	}
	return out
}

func journeyTarGz(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range journeyFiles {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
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
	return buf.Bytes()
}

const journeyServicesJSON = `{"version":2,"project":"shop","services":[{"name":"web","runtime":"node","port":3000,` +
	`"proxy":"/web","dev":"node server.js","start":"node server.js","healthcheck":"/health","cors":false,"passSetCookie":false}]}`

// uploadAs sends the project through the real upload handler as a user of
// tenantID, with the commit it was taken from as provenance.
func uploadAs(t *testing.T, h *sourcehttp.SourceHandler, tenantID, commit string) sourcehttp.SourceUploadResponse {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, f := range [][2]string{{"services_json", journeyServicesJSON}, {"source_commit", commit}, {"source_tree_modified", "true"}} {
		if err := w.WriteField(f[0], f[1]); err != nil {
			t.Fatal(err)
		}
	}
	part, err := w.CreateFormFile("bundle", "bundle.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(journeyTarGz(t)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	user := routestest.DefaultUserContext()
	user.TenantID = tenantID
	rec := httptest.NewRecorder()
	h.Upload(rec, routestest.WithAuth(req.WithContext(dbtx.WithTenantScope(req.Context(), tenantID)), user))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var answer sourcehttp.SourceUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// capturedWorkflows is the workflow submitter of the orchestrator: it keeps
// every spec the orchestrator submits.
type capturedWorkflows struct {
	fakeWorkflowSubmitter
	mu    sync.Mutex
	specs []deploycontracts.WorkflowSpec
}

func (c *capturedWorkflows) Submit(_ context.Context, spec deploycontracts.WorkflowSpec) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.specs = append(c.specs, spec)
	return "wf-" + spec.BuildID, nil
}

func (c *capturedWorkflows) last(t *testing.T) deploycontracts.WorkflowSpec {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.specs) == 0 {
		t.Fatal("the orchestrator submitted no workflow")
	}
	return c.specs[len(c.specs)-1]
}

func journeyOrchestrator(adapter *loopruntimedb.PgxAdapter, sources sourcearchive.Registry, workflows *capturedWorkflows) *builds.BuildOrchestrator {
	return builds.NewBuildOrchestrator(builds.BuildOrchestratorDeps{
		Sources:        sources,
		BuildStore:     store.NewBuildStoreSqlc(adapter),
		ReleaseStore:   store.NewReleaseStoreSqlc(adapter),
		EnvTargetStore: store.NewPostgresEnvironmentTargetStore(adapter, adapter),
		EventStore:     store.NewPostgresEventStore(adapter, adapter),
		Workflow:       workflows,
		Sync:           &fakeSyncClient{},
		Locker:         &lock.PoolEnvironmentLocker{Pool: adapter.Pool},
		GitOps:         &fakeGitOpsPusher{},
	})
}

func journeyApps() []deploycontracts.AppSpec {
	return []deploycontracts.AppSpec{{Name: "web", Type: "server", Port: 3000, Runtime: "node"}}
}

// renderedWorkflow is the Argo workflow the real builder makes of a spec.
func renderedWorkflow(t *testing.T, spec deploycontracts.WorkflowSpec) *forge.Workflow {
	t.Helper()
	wf, err := argo.NewWorkflowBuilder(argo.InfraParams{RegistryURL: "registry.test", BaseDomain: "apps.test"}).Build(spec)
	if err != nil {
		t.Fatalf("build the workflow: %v", err)
	}
	return wf
}

func dagTasks(t *testing.T, wf *forge.Workflow) []*forge.Task {
	t.Helper()
	for _, tmpl := range wf.Templates {
		if dag, ok := tmpl.(*forge.DAG); ok {
			return dag.Tasks
		}
	}
	t.Fatal("the workflow has no DAG")
	return nil
}

func taskArguments(t *testing.T, wf *forge.Workflow, name string) map[string]string {
	t.Helper()
	for _, task := range dagTasks(t, wf) {
		if task.Name != name {
			continue
		}
		params := map[string]string{}
		for _, p := range task.Arguments {
			if p.Value != nil {
				params[p.Name] = *p.Value
			}
		}
		return params
	}
	t.Fatalf("the workflow has no %s task", name)
	return nil
}

// successDependencies are the tasks whose success task needs before it runs.
// A `dependencies` entry means success in Argo; in a `depends` expression only
// a top-level `<task>.Succeeded` term does, since a bare name also lets a
// skipped task through and any `||` can let a failure through.
func successDependencies(task *forge.Task) []string {
	deps := append([]string(nil), task.Dependencies...)
	expr := strings.TrimSpace(task.Depends)
	if expr == "" || strings.Contains(expr, "||") || strings.ContainsAny(expr, "()!") {
		return deps
	}
	for _, term := range strings.Split(expr, "&&") {
		if name, ok := strings.CutSuffix(strings.TrimSpace(term), ".Succeeded"); ok {
			deps = append(deps, name)
		}
	}
	return deps
}

// waitsForSuccessOf reports whether task runs only after target succeeded,
// directly or through tasks that each need the success of the next. A target
// that continues on failure lets its dependents run after it failed.
func waitsForSuccessOf(tasks map[string]*forge.Task, task, target string, seen map[string]bool) bool {
	if t := tasks[target]; t == nil || (t.ContinueOn != nil && (t.ContinueOn.Failed || t.ContinueOn.Error)) {
		return false
	}
	if seen[task] {
		return false
	}
	seen[task] = true
	for _, d := range successDependencies(tasks[task]) {
		if d == target || (tasks[d] != nil && waitsForSuccessOf(tasks, d, target, seen)) {
			return true
		}
	}
	return false
}

// The check above refuses the DAGs that let a task run after a failed clone.
func TestTheJourneysDAGCheckRefusesARunAfterAFailedClone(t *testing.T) {
	clone := &forge.Task{Name: "clone-repo"}
	cases := map[string]map[string]*forge.Task{
		"a failure condition":   {"build": {Name: "build", Depends: "clone-repo.Failed"}},
		"success or failure":    {"build": {Name: "build", Depends: "clone-repo.Succeeded || clone-repo.Failed"}},
		"any completion":        {"build": {Name: "build", Depends: "clone-repo"}},
		"a name in another one": {"build": {Name: "build", Depends: "validate.Succeeded"}, "validate": {Name: "validate", Depends: "clone-repo.Failed"}},
	}
	for name, tasks := range cases {
		tasks["clone-repo"] = clone
		if waitsForSuccessOf(tasks, "build", "clone-repo", map[string]bool{}) {
			t.Errorf("%s: the check accepted a build that runs after a failed clone", name)
		}
	}
	continued := map[string]*forge.Task{
		"clone-repo": {Name: "clone-repo", ContinueOn: &model.ContinueOn{Failed: true}},
		"build":      {Name: "build", Dependencies: []string{"clone-repo"}},
	}
	if waitsForSuccessOf(continued, "build", "clone-repo", map[string]bool{}) {
		t.Error("the check accepted a clone that continues on failure")
	}
	ok := map[string]*forge.Task{
		"clone-repo": clone,
		"validate":   {Name: "validate", Dependencies: []string{"clone-repo"}},
		"build":      {Name: "build", Depends: "validate.Succeeded && cache.Succeeded"},
	}
	if !waitsForSuccessOf(ok, "build", "clone-repo", map[string]bool{}) {
		t.Error("the check refused a build that waits for a successful clone")
	}
}

// repoRoot is the root of the loop-runtime repository.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// renderedCloneScript is the script the clone step of the chart runs, from
// `helm template`, with the values staging renders it with.
func renderedCloneScript(t *testing.T) string {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatalf("helm is required to render the clone template: %v", err)
	}
	out, err := exec.Command(helm, "template", "journey", filepath.Join(repoRoot(t), "charts", "loop-runtime-build-cwts"),
		"--set", "images.cloneRunner=registry.test/loopruntime-clone-runner:journey",
		// The key-pair profile: the test hands build-object a key and the endpoint
		// of objectsServer in its environment.
		"--set", "objectStorage.credentials=secret",
		"--set", "objectStorage.endpoint=http://objects.invalid",
		"--set", "sourceBucket="+journeyBucket).Output()
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	for _, doc := range strings.Split(string(out), "\n---") {
		var cwt struct {
			Kind string `json:"kind"`
			Spec struct {
				Templates []struct {
					Name      string `json:"name"`
					Container struct {
						Image   string   `json:"image"`
						Command []string `json:"command"`
					} `json:"container"`
				} `json:"templates"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &cwt); err != nil || cwt.Kind != "ClusterWorkflowTemplate" {
			continue
		}
		for _, tpl := range cwt.Spec.Templates {
			if tpl.Name == "clone-repo" {
				if len(tpl.Container.Command) != 3 {
					t.Fatalf("clone-repo runs %v, want sh -c <script>", tpl.Container.Command)
				}
				return tpl.Container.Command[2]
			}
		}
	}
	t.Fatal("the chart renders no clone-repo template")
	return ""
}

// sourceUnpackBinary builds cmd/source-unpack, the command the runner image
// carries.
func sourceUnpackBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "source-unpack")
	build := exec.Command("go", "build", "-o", bin, "./cmd/source-unpack")
	build.Dir = filepath.Join(repoRoot(t), "api")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build source-unpack: %v\n%s", err, out)
	}
	return bin
}

type cloneRun struct {
	out       string
	err       error
	workspace string
}

// buildObjectBinary builds cmd/build-object, the command the runner image
// carries to reach the object store.
func buildObjectBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "build-object")
	build := exec.Command("go", "build", "-o", bin, "./cmd/build-object")
	build.Dir = filepath.Join(repoRoot(t), "api")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build build-object: %v\n%s", err, out)
	}
	return bin
}

// objectsServer answers the path-style GET and HEAD build-object sends with the
// files of the directory object store.
func objectsServer(t *testing.T, objects *dirObjects) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		data, err := os.ReadFile(objects.path(bucket, key))
		if err != nil {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			}
			return
		}
		w.Header().Set("ETag", `"journey"`)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// runCloneStep runs the rendered clone script as the pod would, with the
// parameters of the workflow's clone task, the real source-unpack, and the
// real build-object reading the directory object store over S3. /volume (the workspace
// volume) and /tmp move into a temporary directory; nothing else in the script
// changes. The step publishes the tree as /volume/source, the subdirectory the
// later steps mount as /workspace.
func runCloneStep(t *testing.T, script, unpack string, objects *dirObjects, params map[string]string) cloneRun {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	for _, dir := range []string{bin, filepath.Join(root, "volume"), filepath.Join(root, "tmp")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(unpack, filepath.Join(bin, "source-unpack")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(buildObjectBinary(t), filepath.Join(bin, "build-object")); err != nil {
		t.Fatal(err)
	}
	// The PATH holds only what the runner image has and the step uses: the host's git, or
	// any tool of the host, cannot stand in for the archive the step downloads.
	for _, tool := range []string{"sh", "bash", "rm", "ls", "cp", "cat"} {
		host, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("the clone step needs %s: %v", tool, err)
		}
		if err := os.Symlink(host, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	tools := map[string]string{
		"sleep": "exit 0",
	}
	for name, body := range tools {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil { //nolint:gosec // an executable stand-in
			t.Fatal(err)
		}
	}
	rendered := strings.NewReplacer("/volume", root+"/volume", "/tmp/", root+"/tmp/").Replace(script)
	for name, value := range params {
		rendered = strings.ReplaceAll(rendered, "{{inputs.parameters."+name+"}}", value)
	}
	if strings.Contains(rendered, "{{inputs.parameters.") {
		t.Fatalf("the clone script names a parameter the workflow does not pass:\n%s", rendered)
	}
	env := []string{"PATH=" + bin, "HOME=" + root, "TMPDIR=" + filepath.Join(root, "tmp"),
		"AWS_ENDPOINT_URL_S3=" + objectsServer(t, objects), "AWS_REGION=us-east-1",
		"AWS_ACCESS_KEY_ID=k", "AWS_SECRET_ACCESS_KEY=s",
		"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(root, "no-credentials-file")}
	probe := exec.Command(filepath.Join(bin, "bash"), "-c", "command -v git")
	probe.Env = env
	if out, err := probe.CombinedOutput(); err == nil {
		t.Fatalf("git is on the clone step's PATH (%s): the step must build from the archive alone", strings.TrimSpace(string(out)))
	}
	cmd := exec.Command(filepath.Join(bin, "bash"), "-c", rendered)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return cloneRun{out: string(out), err: err, workspace: filepath.Join(root, "volume", "source")}
}

func assertJourneyProject(t *testing.T, workspace string) {
	t.Helper()
	for name, body := range journeyFiles {
		got, err := os.ReadFile(filepath.Join(workspace, name))
		if err != nil || string(got) != body {
			t.Fatalf("%s in the workspace = %q, %v; want the uploaded file", name, got, err)
		}
	}
}

// finishBuilds marks every build of a tenant SUCCEEDED, as a retained build
// is, through the cross-tenant pool the background loops use, so a redeploy is
// not refused as in progress. Time is not touched: a test that needs an
// archive to look old runs the collector with a clock moved ahead (laterBy).
func finishBuilds(t *testing.T, tenantID string) {
	t.Helper()
	if _, err := workerPool(t).Exec(context.Background(),
		`UPDATE builds SET status = 'SUCCEEDED', finished_at = now() WHERE tenant_id = $1`, tenantID); err != nil {
		t.Fatalf("finish the builds of %s: %v", tenantID, err)
	}
}

// laterBy is a clock that reads age past the real time, truncated as
// PostgreSQL stores a timestamp.
func laterBy(age time.Duration) func() time.Time {
	return func() time.Time { return time.Now().Add(age).Truncate(time.Microsecond) }
}

// forgetBuilds removes the build history of the tenants, which does not
// cascade with them: a rerun would otherwise meet its own last build still
// RUNNING and be refused.
func forgetBuilds(t *testing.T, tenants ...string) {
	t.Helper()
	worker := workerPool(t)
	for _, tenant := range tenants {
		for _, q := range []string{
			"DELETE FROM sse_events WHERE build_id IN (SELECT id FROM builds WHERE tenant_id = $1)",
			"DELETE FROM environment_targets WHERE tenant_id = $1",
			"DELETE FROM releases WHERE tenant_id = $1",
			"DELETE FROM builds WHERE tenant_id = $1",
		} {
			if _, err := worker.Exec(context.Background(), q, tenant); err != nil {
				t.Fatalf("forget builds %q: %v", q, err)
			}
		}
	}
}

func TestASourceTravelsFromUploadToTheRenderedCloneStep(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tenant, other = "source-journey-uid", "acct-source-journey", "tn-source-journey-a", "tn-source-journey-b"
	forgetBuilds(t, tenant, other)
	projectCapSeed(t, seed, owner, acct, tenant, other, "starter")
	t.Cleanup(func() {
		forgetBuilds(t, tenant, other)
		projectCapCleanup(t, seed, owner)
		forgetSources(t, tenant, other)
	})
	ctx := dbtx.WithTenantScope(context.Background(), tenant)

	adapter := tenantScopedRequestPool(t, 4)
	sources := &store.PostgresSourceArchiveStore{DB: adapter}
	objects := &dirObjects{root: t.TempDir()}
	workflows := &capturedWorkflows{}
	orch := journeyOrchestrator(adapter, sources, workflows)
	script, unpack := renderedCloneScript(t), sourceUnpackBinary(t)

	// 1. Upload: packed, recorded in PostgreSQL, stored under its digest.
	commit := strings.Repeat("c0", 20)
	answer := uploadAs(t, sourcehttp.NewSourceHandler(objects, sources), tenant, commit)
	if !objects.has(journeyBucket, storedKey(t, sources, tenant, answer.CommitSHA)) {
		t.Fatal("the upload stored no object for the reference it answered with")
	}

	// 2. A real submission resolves the reference to that archive.
	if _, err := orch.SubmitBuild(ctx, deploycontracts.SubmitBuildRequest{
		TenantID: tenant, ProjectID: "shop", Environment: "production", CommitSHA: answer.CommitSHA,
		Apps: journeyApps(), CreatedBy: owner,
	}); err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	spec := workflows.last(t)
	if spec.SourceDigest != answer.SourceDigest || spec.SourceSize != answer.SourceSize {
		t.Fatalf("submitted %s (%d bytes), uploaded %s (%d bytes)", spec.SourceDigest, spec.SourceSize, answer.SourceDigest, answer.SourceSize)
	}

	// 3. The workflow hands the clone task the archive, and nothing builds
	// before the clone task succeeded.
	wf := renderedWorkflow(t, spec)
	params := taskArguments(t, wf, "clone-repo")
	tasks := map[string]*forge.Task{}
	for _, task := range dagTasks(t, wf) {
		tasks[task.Name] = task
	}
	for name := range tasks {
		if name != "clone-repo" && !waitsForSuccessOf(tasks, name, "clone-repo", map[string]bool{}) {
			t.Errorf("task %s does not wait for clone-repo to succeed: it could start after a failed integrity check", name)
		}
	}

	// 4. The rendered clone step prepares exactly the uploaded tree.
	run := runCloneStep(t, script, unpack, objects, params)
	if run.err != nil {
		t.Fatalf("clone step: %v\n%s", run.err, run.out)
	}
	assertJourneyProject(t, run.workspace)
	if !strings.Contains(run.out, `::loop-runtime:: phase=clone step=clone-repo level=info msg="Source fetched and verified`) {
		t.Fatalf("the clone step wrote no line the Logs tab shows:\n%s", run.out)
	}

	// 5. One byte changed in storage: the clone step fails its integrity check
	// and leaves the workspace without the project.
	key := objects.path(journeyBucket, storedKey(t, sources, tenant, answer.CommitSHA))
	good, err := os.ReadFile(key) //nolint:gosec // a path inside the test's directory
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(good)
	bad[len(bad)/2] ^= 0xff
	if err := os.WriteFile(key, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt := runCloneStep(t, script, unpack, objects, params)
	if corrupt.err == nil {
		t.Fatalf("the clone step passed a corrupted archive:\n%s", corrupt.out)
	}
	if !strings.Contains(corrupt.out, `level=error msg="The source of this build failed its integrity check and was not built"`) {
		t.Fatalf("the failure does not say why:\n%s", corrupt.out)
	}
	if entries, _ := os.ReadDir(corrupt.workspace); len(entries) != 0 {
		t.Fatalf("the corrupted archive left %d entries in the workspace", len(entries))
	}
	// Another valid archive of exactly the same size: only the digest tells it
	// apart, so this is what proves the clone step checks the digest.
	if err := os.WriteFile(key, sameSizeOtherArchive(t, len(good)), 0o600); err != nil {
		t.Fatal(err)
	}
	swapped := runCloneStep(t, script, unpack, objects, params)
	if swapped.err == nil || !strings.Contains(swapped.out, `msg="The source of this build failed its integrity check and was not built"`) {
		t.Fatalf("the clone step took another valid archive of the same size (err=%v):\n%s", swapped.err, swapped.out)
	}
	if entries, _ := os.ReadDir(swapped.workspace); len(entries) != 0 {
		t.Fatalf("the swapped archive left %d entries in the workspace", len(entries))
	}
	if err := os.WriteFile(key, good, 0o600); err != nil {
		t.Fatal(err)
	}

	// 6. Long after, the build is retained and its source is collected by
	// reference only: a redeploy of the same reference needs no new upload.
	finishBuilds(t, tenant)
	collector := &sourcearchive.Collector{
		Store: &store.PostgresSourceArchiveStore{DB: &loopruntimedb.PgxAdapter{Pool: workerPool(t)}}, Objects: objects,
		Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour, Now: laterBy(60 * 24 * time.Hour),
	}
	if _, err := collector.RunOnce(context.Background()); err != nil {
		t.Fatalf("collector: %v", err)
	}
	if _, err := orch.SubmitBuild(ctx, deploycontracts.SubmitBuildRequest{
		TenantID: tenant, ProjectID: "shop", Environment: "production", CommitSHA: answer.CommitSHA,
		Apps: journeyApps(), CreatedBy: owner,
	}); err != nil {
		t.Fatalf("redeploy of a build retained past the window: %v", err)
	}
	again := runCloneStep(t, script, unpack, objects, taskArguments(t, renderedWorkflow(t, workflows.last(t)), "clone-repo"))
	if again.err != nil {
		t.Fatalf("clone step of the redeploy: %v\n%s", again.err, again.out)
	}
	assertJourneyProject(t, again.workspace)

	// 7. Another tenant cannot build from this tenant's reference.
	if _, err := orch.SubmitBuild(dbtx.WithTenantScope(context.Background(), other), deploycontracts.SubmitBuildRequest{
		TenantID: other, ProjectID: "shop", Environment: "production", CommitSHA: answer.CommitSHA,
		Apps: journeyApps(), CreatedBy: owner,
	}); !errors.Is(err, loopruntimeerrors.ErrSourceNotFound) {
		t.Fatalf("another tenant submitted with this tenant's reference: err = %v, want ErrSourceNotFound", err)
	}
}

// The collector deletes an archive only when no build references it and
// nothing used it within the window; an archive a retained build references
// stays however old it is.
func TestSourceCollectorKeepsTheSourceOfARetainedBuild(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tenant, other = "source-gc-uid", "acct-source-gc", "tn-source-gc-a", "tn-source-gc-b"
	forgetBuilds(t, tenant, other)
	projectCapSeed(t, seed, owner, acct, tenant, other, "starter")
	t.Cleanup(func() {
		forgetBuilds(t, tenant, other)
		projectCapCleanup(t, seed, owner)
		forgetSources(t, tenant, other)
	})
	worker := &loopruntimedb.PgxAdapter{Pool: workerPool(t)}
	sources := &store.PostgresSourceArchiveStore{DB: worker}
	objects := &dirObjects{root: t.TempDir()}
	ctx := context.Background()

	record := func(ref, digest string) {
		t.Helper()
		if err := sources.Publish(ctx, tenant, ref, sourcearchive.Record{
			Archive: sourcearchive.Archive{Digest: digest, Size: 10}, Origin: sourcearchive.OriginGitHub, CommitSHA: ref,
		}, func(ctx context.Context, key string) error {
			return objects.Upload(ctx, journeyBucket, key, strings.NewReader("archive"))
		}); err != nil {
			t.Fatalf("Publish %s: %v", ref, err)
		}
	}
	retained, unreferenced := strings.Repeat("1", 64), strings.Repeat("2", 64)
	record(strings.Repeat("a", 40), retained)
	record(strings.Repeat("b", 40), retained) // another commit with the same tree
	record(strings.Repeat("c", 40), unreferenced)
	retainedKey := storedKey(t, sources, tenant, strings.Repeat("a", 40))
	if other := storedKey(t, sources, tenant, strings.Repeat("b", 40)); other != retainedKey {
		t.Fatalf("two references of one archive resolve to two objects, %s and %s", retainedKey, other)
	}
	unreferencedKey := storedKey(t, sources, tenant, strings.Repeat("c", 40))
	if _, err := worker.Pool.Exec(ctx,
		`INSERT INTO builds (id, tenant_id, project_id, environment, status, correlation_id, created_by, commit_sha, source_digest, source_size)
		 VALUES ('build-source-gc', $1, 'shop', 'production', 'SUCCEEDED', 'corr', $2, $3, $4, 10)`,
		tenant, owner, strings.Repeat("a", 40), retained); err != nil {
		t.Fatalf("seed the retained build: %v", err)
	}
	collector := &sourcearchive.Collector{Store: sources, Objects: objects, Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour, Now: laterBy(400 * 24 * time.Hour)}
	deleted, err := collector.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	if deleted != 1 || objects.has(journeyBucket, unreferencedKey) {
		t.Fatalf("deleted %d; the unreferenced archive is still stored: %v", deleted, objects.has(journeyBucket, unreferencedKey))
	}
	if _, err := sources.Lookup(ctx, tenant, strings.Repeat("c", 40)); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("the collected reference still resolves: %v", err)
	}
	if !objects.has(journeyBucket, retainedKey) {
		t.Fatal("the archive of a retained build was deleted")
	}
	for _, ref := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		if _, err := sources.Lookup(ctx, tenant, ref); err != nil {
			t.Fatalf("a reference of the retained archive no longer resolves: %s: %v", ref, err)
		}
	}

	// A removal that fails stays queued with its object, so a later run, once
	// the retry is due, removes it.
	if _, err := worker.Pool.Exec(ctx, `DELETE FROM builds WHERE id = 'build-source-gc'`); err != nil {
		t.Fatal(err)
	}
	failing := &sourcearchive.Collector{Store: sources, Objects: failingRemover{}, Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour, Now: laterBy(400 * 24 * time.Hour)}
	if n, _ := failing.RunOnce(ctx); n != 0 {
		t.Fatalf("a failed removal counted %d archives as deleted", n)
	}
	if !objects.has(journeyBucket, retainedKey) {
		t.Fatal("a failed removal lost the object")
	}
	retryDue := laterBy(400*24*time.Hour + time.Hour)
	retry := &sourcearchive.Collector{Store: sources, Objects: objects, Bucket: journeyBucket, KeepUnused: 7 * 24 * time.Hour, Now: retryDue}
	if n, err := retry.RunOnce(ctx); err != nil || n != 1 || objects.has(journeyBucket, retainedKey) {
		t.Fatalf("the next run after a failed removal = %d, %v; want the object removed", n, err)
	}
}

// objectAlreadyStored stands for a store step whose object is in place.
func objectAlreadyStored(context.Context, string) error { return nil }

type failingRemover struct{}

func (failingRemover) Remove(context.Context, string, string) error {
	return errors.New("503 slow down")
}

// The upload and resolve paths run on the API's own role. Its grants must
// cover what they execute, and Row Level Security keeps each tenant's
// references and their provenance to itself.
func TestSourceArchivesOnTheAPIPoolStayInTheirTenant(t *testing.T) {
	requireTheWorkerRolesOwnPrivileges(t)
	seed := openSeed(t)
	const owner, acct, tnA, tnB = "source-api-uid", "acct-source-api", "tn-source-api-a", "tn-source-api-b"
	projectCapSeed(t, seed, owner, acct, tnA, tnB, "starter")
	t.Cleanup(func() { projectCapCleanup(t, seed, owner) })
	api := &store.PostgresSourceArchiveStore{DB: apiRequestPool(t)}
	ctx := context.Background()

	digest := strings.Repeat("e", 64)
	ref := sourcearchive.UploadRef(digest)
	first := sourcearchive.Record{Archive: sourcearchive.Archive{Digest: digest, Size: 7}, Origin: sourcearchive.OriginUpload, CommitSHA: strings.Repeat("1", 40)}
	second := sourcearchive.Record{Archive: first.Archive, Origin: sourcearchive.OriginUpload, CommitSHA: strings.Repeat("2", 40), TreeModified: true}
	for _, rec := range []sourcearchive.Record{first, second} {
		if err := api.Publish(ctx, tnA, ref, rec, objectAlreadyStored); err != nil {
			t.Fatalf("Record on the API role: %v", err)
		}
	}
	if got, err := api.Lookup(ctx, tnA, ref); err != nil || got.Archive != first.Archive {
		t.Fatalf("Lookup on the API role = %+v, %v", got, err)
	}
	uploads, err := api.Uploads(ctx, tnA, ref)
	if err != nil || len(uploads) != 2 || uploads[0].CommitSHA != second.CommitSHA || !uploads[0].TreeModified || uploads[1].CommitSHA != first.CommitSHA {
		t.Fatalf("Uploads = %+v, %v; want both uploads, newest first, each with its own commit", uploads, err)
	}

	if _, err := api.Lookup(ctx, tnB, ref); !errors.Is(err, sourcearchive.ErrNotRecorded) {
		t.Fatalf("tenant B resolved tenant A's reference: %v", err)
	}
	if got, err := api.Uploads(ctx, tnB, ref); err != nil || len(got) != 0 {
		t.Fatalf("tenant B read tenant A's uploads: %+v, %v", got, err)
	}
	// Recording the same reference in tenant B is B's own row, not a conflict
	// with A's: the reference is per tenant.
	other := first
	other.Digest = strings.Repeat("f", 64)
	if err := api.Publish(ctx, tnB, ref, other, objectAlreadyStored); err != nil {
		t.Fatalf("tenant B recording its own reference: %v", err)
	}
	if got, _ := api.Lookup(ctx, tnA, ref); got.Archive != first.Archive {
		t.Fatalf("tenant B's record changed tenant A's: %+v", got)
	}
}
