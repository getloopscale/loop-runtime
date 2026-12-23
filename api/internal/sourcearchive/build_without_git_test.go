// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package sourcearchive_test

import (
	"github.com/getloopscale/loop-runtime/pkg/naming"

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
	"io"
	"log/slog"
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

	"github.com/getloopscale/loop-runtime/api/internal/builds/argo"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/github"
	"github.com/getloopscale/loop-runtime/api/internal/routestest"
	"github.com/getloopscale/loop-runtime/api/internal/source/sourcehttp"
	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// The project every path below hands the platform: the same tree, so every
// path must produce the same archive.
var projectFiles = map[string]string{
	"loopscale.yaml":  "project: shop\napps:\n  web:\n    runtime: node\n    start: node server.js\n",
	"server.js":       "require('http').createServer((q, s) => s.end('ok')).listen(3000)\n",
	"lib/handlers.js": "module.exports = {}\n",
}

const sourceBucket = "loop-runtime-builds"

// bucket is object storage in memory, which the build reads back from.
type bucket struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (b *bucket) Upload(_ context.Context, bucketName, key string, data io.Reader) error {
	raw, err := io.ReadAll(data)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[bucketName+"/"+key] = raw
	return nil
}

func (b *bucket) get(bucketName, key string) ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.objects[bucketName+"/"+key]
	return raw, ok
}

func (b *bucket) put(bucketName, key string, raw []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[bucketName+"/"+key] = raw
}

// registry is source_archives in memory.
type registry struct {
	mu      sync.Mutex
	records map[string]sourcearchive.Record
}

func (x *registry) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context, string) error) error {
	// A fake stores every archive under one object id.
	rec.ObjectID = "00000000-0000-4000-8000-000000000001"
	if err := store(ctx, sourcearchive.ObjectKey(tenantID, rec.Digest, rec.ObjectID)); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (r *registry) recordArchive(_ context.Context, tenantID, ref string, rec sourcearchive.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if kept, ok := r.records[tenantID+"/"+ref]; ok && kept.Archive != rec.Archive {
		return sourcearchive.ErrReferenceConflict
	}
	r.records[tenantID+"/"+ref] = rec
	return nil
}

func (r *registry) Lookup(_ context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.records[tenantID+"/"+ref]
	if !ok {
		return sourcearchive.Record{}, sourcearchive.ErrNotRecorded
	}
	return rec, nil
}

// buildSubmitter keeps the reference of every push build.
type buildSubmitter struct {
	mu   sync.Mutex
	refs []string
}

func (s *buildSubmitter) SubmitBuildFromWebhook(_ context.Context, req github.WebhookBuildRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refs = append(s.refs, req.CommitSHA)
	return nil
}

// projectTarGz writes files as a tar.gz, each under prefix.
func projectTarGz(t *testing.T, prefix string, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // not the canonical order
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		body := files[name]
		hdr := &tar.Header{Name: prefix + name, Mode: 0o664, Size: int64(len(body)), Typeflag: tar.TypeReg, ModTime: time.Now(), Uname: "dev"}
		if err := tw.WriteHeader(hdr); err != nil {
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

// fakeGitHub serves the installation token, commit statuses and the tarball
// of every commit, whose entries sit under "acme-shop-<sha>/" as GitHub's do.
func fakeGitHub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/tarball/"):
			sha := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(projectTarGz(t, "acme-shop-"+sha+"/", projectFiles))
		case strings.Contains(r.URL.Path, "/statuses/"):
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_test", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func appClient(t *testing.T, apiBase string) *github.AppClient {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	c, err := github.NewAppClient(1, string(keyPEM), apiBase)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// upload posts the project as the CLI does and answers the id to deploy.
func upload(t *testing.T, h *sourcehttp.SourceHandler) string {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("services_json", `{"version":1,"services":[{"name":"web","runtime":"node","port":3000,"proxy":"/web","dev":"node server.js","start":"node server.js","healthcheck":"/health","cors":false,"passSetCookie":false}]}`)
	part, err := w.CreateFormFile("bundle", "bundle.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(projectTarGz(t, "", projectFiles))
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/source/upload", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	rec := httptest.NewRecorder()
	h.Upload(rec, routestest.WithAuth(req, routestest.DefaultUserContext()))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var answer sourcehttp.SourceUploadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	return answer.CommitSHA
}

// build is what the platform does with a source reference: the orchestrator's
// resolution, the real workflow builder, and the clone step, which downloads
// the object its parameters name and runs what source-unpack runs.
func build(t *testing.T, objects *bucket, sources *registry, tenantID, ref string) (string, error) {
	t.Helper()
	rec, err := sources.Lookup(context.Background(), tenantID, ref)
	if err != nil {
		return "", err
	}
	apps := []deploycontracts.AppSpec{{Name: "web", Type: "server", Port: 3000, Runtime: "node"}}
	unit, err := deploycontracts.NormalizeApp("web", apps[0])
	if err != nil {
		t.Fatal(err)
	}
	plan, planErr := deploycontracts.CreateBuildPlan([]deploycontracts.AppUnit{unit}, naming.TenantRegistry{Host: "registry.test", Prefix: "loop-runtime-tenants"}, tenantID, "proj-0a1b2c3d", ref, "build-0123456789abcdef")
	if planErr != nil {
		t.Fatalf("CreateBuildPlan: %v", planErr)
	}
	wf, err := argo.NewWorkflowBuilder(argo.InfraParams{RegistryURL: "registry.test", BaseDomain: "apps.test"}).Build(deploycontracts.WorkflowSpec{
		BuildID: "build-1", TenantID: tenantID, ProjectID: "shop", Environment: "production", CommitSHA: ref,
		SourceDigest: rec.Digest, SourceSize: rec.Size, SourceObjectID: rec.ObjectID, Apps: apps, Plan: &plan,
	})
	if err != nil {
		t.Fatalf("workflow: %v", err)
	}
	params := cloneParams(t, wf)
	size, err := strconv.ParseInt(params["source-size"], 10, 64)
	if err != nil {
		t.Fatalf("source-size %q: %v", params["source-size"], err)
	}
	raw, ok := objects.get(sourceBucket, sourcearchive.ObjectKey(params["tenant-id"], params["source-digest"], params["source-object"]))
	if !ok {
		t.Fatalf("the clone step finds no object for %v", params)
	}
	downloaded := filepath.Join(t.TempDir(), "source.tar.gz")
	if err := os.WriteFile(downloaded, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	_, err = sourcearchive.Unpack(downloaded, params["source-digest"], size, workspace)
	return workspace, err
}

func cloneParams(t *testing.T, wf *forge.Workflow) map[string]string {
	t.Helper()
	for _, tmpl := range wf.Templates {
		dag, ok := tmpl.(*forge.DAG)
		if !ok {
			continue
		}
		for _, task := range dag.Tasks {
			if task.Name != "clone-repo" {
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
	}
	t.Fatal("the workflow has no clone-repo task")
	return nil
}

func assertProject(t *testing.T, workspace string) {
	t.Helper()
	for name, body := range projectFiles {
		got, err := os.ReadFile(filepath.Join(workspace, name))
		if err != nil || string(got) != body {
			t.Fatalf("%s in the workspace = %q, %v; want the project's file", name, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, ".git")); !os.IsNotExist(err) {
		t.Fatalf("the workspace holds a .git directory: %v", err)
	}
}

// The build of every source path, upload, GitHub push, preview and the reuse of
// a reference by a redeploy, receives the same verified archive with no Git
// on the machine, and a corrupted archive stops the build before it extracts a
// file. The parts that need a cluster (Gitea and Argo CD uninstalled) are the
// installation's to prove; nothing here talks to either.
func TestBuildConsumesVerifiedSourceWithoutGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := exec.LookPath("git"); err == nil {
		t.Fatal("git is still on PATH")
	}
	objects := &bucket{objects: map[string][]byte{}}
	sources := &registry{records: map[string]sourcearchive.Record{}}
	tenant := routestest.DefaultUserContext().TenantID
	gh := fakeGitHub(t)
	submitter := &buildSubmitter{}
	deployer := github.NewAutoDeployer(github.AutoDeployConfig{
		AppClient: appClient(t, gh.URL), ObjectStore: objects, SourceArchives: sources,
		BuildSubmitter: submitter, SourceBucket: sourceBucket,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	uploads := sourcehttp.NewSourceHandler(objects, sources, sourcehttp.WithSourceBucket(sourceBucket))

	// Upload.
	uploadRef := upload(t, uploads)
	ws, err := build(t, objects, sources, tenant, uploadRef)
	if err != nil {
		t.Fatalf("build of the upload: %v", err)
	}
	assertProject(t, ws)

	// GitHub push.
	const pushSHA = "1111111111111111111111111111111111111111"
	if err := deployer.HandlePush(context.Background(), github.PushRequest{
		RepoFullName: "acme/shop", Branch: "main", CommitSHA: pushSHA, InstallationID: 7,
		TenantID: tenant, ProjectName: "shop",
	}); err != nil {
		t.Fatalf("push: %v", err)
	}
	if len(submitter.refs) != 1 || submitter.refs[0] != pushSHA {
		t.Fatalf("push builds %v, want one of %s", submitter.refs, pushSHA)
	}
	ws, err = build(t, objects, sources, tenant, pushSHA)
	if err != nil {
		t.Fatalf("build of the push: %v", err)
	}
	assertProject(t, ws)

	// Preview.
	const previewSHA = "2222222222222222222222222222222222222222"
	if _, err := deployer.PrepareSourceBundle(context.Background(), "acme/shop", previewSHA, 7, tenant); err != nil {
		t.Fatalf("preview: %v", err)
	}
	ws, err = build(t, objects, sources, tenant, previewSHA)
	if err != nil {
		t.Fatalf("build of the preview: %v", err)
	}
	assertProject(t, ws)

	// One tree, one archive, whatever path brought it.
	up, _ := sources.Lookup(context.Background(), tenant, uploadRef)
	push, _ := sources.Lookup(context.Background(), tenant, pushSHA)
	preview, _ := sources.Lookup(context.Background(), tenant, previewSHA)
	if up.Archive != push.Archive || push.Archive != preview.Archive {
		t.Fatalf("one tree gave %+v, %+v and %+v", up.Archive, push.Archive, preview.Archive)
	}
	if push.CommitSHA != pushSHA || push.Origin != sourcearchive.OriginGitHub {
		t.Fatalf("the push is recorded as %+v, want its commit as provenance", push)
	}

	// Reuse: a redeploy names the reference again and gets the same archive.
	if again := upload(t, uploads); again != uploadRef {
		t.Fatalf("uploading the same tree again answered %s, want %s", again, uploadRef)
	}
	ws, err = build(t, objects, sources, tenant, uploadRef)
	if err != nil {
		t.Fatalf("redeploy: %v", err)
	}
	assertProject(t, ws)

	// A corrupted object stops the build before a file is written.
	resolved, err := sources.Lookup(context.Background(), tenant, uploadRef)
	if err != nil {
		t.Fatal(err)
	}
	key := sourcearchive.ObjectKey(tenant, up.Digest, resolved.ObjectID)
	raw, _ := objects.get(sourceBucket, key)
	flipped := bytes.Clone(raw)
	flipped[len(flipped)/2] ^= 0xff
	objects.put(sourceBucket, key, flipped)
	ws, err = build(t, objects, sources, tenant, pushSHA)
	if !errors.Is(err, sourcearchive.ErrDigestMismatch) {
		t.Fatalf("build of a corrupted archive: %v, want ErrDigestMismatch", err)
	}
	if entries, _ := os.ReadDir(ws); len(entries) != 0 {
		t.Fatalf("a corrupted archive wrote %d entries", len(entries))
	}
	objects.put(sourceBucket, key, raw[:len(raw)-1])
	if _, err := build(t, objects, sources, tenant, previewSHA); !errors.Is(err, sourcearchive.ErrSizeMismatch) {
		t.Fatalf("build of a truncated archive: %v, want ErrSizeMismatch", err)
	}
}
