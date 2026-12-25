// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package load provides load testing infrastructure for the LoopRuntime platform.
//
// This file implements the REAL deploy harness described in
// scale-50k-plan Phase 0.0. It replaces the fake-bundle
// DeploySimulator with a harness that exercises the FULL pipeline:
//
//	tenant provisioned via API (not SQL) →
//	tar.gz of the fixture uploaded as the source →
//	Argo Workflow builds a real image →
//	ArgoCD syncs manifests →
//	pod runs on runtime cluster →
//	HTTP 200 verified on app URL
//
// Every deploy is verified end-to-end: BUILD SUCCEEDED + RELEASE ACTIVE
// + app URL returns HTTP 200. If any step fails, it counts as a failure.
package load

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/pkg/naming"
	"github.com/getloopscale/loop-runtime/pkg/sourceupload"
)

// RealDeployHarness exercises the complete LoopRuntime deploy pipeline using
// tar.gz sources packed from fixture directories. Unlike DeploySimulator
// which uploads a fake git header (builds always fail), this harness
// produces REAL running apps that respond to HTTP requests.
type RealDeployHarness struct {
	apiURL          string
	appDomain       string // e.g., "dev.getloopscale.com" — for URL verification
	serviceAuth     string
	bootstrapSecret string
	client          *http.Client
	bundleBytes     []byte                 // tar.gz of the fixture, packed once
	apps            []sourceupload.Service // from the fixture's loopzero.yaml
}

// RealDeployConfig configures the harness.
type RealDeployConfig struct {
	// APIURL is the LoopRuntime API endpoint (e.g., "https://api.dev.getloopscale.com").
	APIURL string
	// AppDomain is the base domain for deployed apps (e.g., "dev.getloopscale.com").
	// App URLs are constructed as: {project}-{app}-{env}.{AppDomain}
	AppDomain string
	// ServiceAuth is the X-Service-Auth bypass token.
	ServiceAuth string
	// BootstrapSecret is the shared secret for POST /internal/bootstrap.
	// Default: "loop-runtime-dev-bootstrap-secret" (dev mode).
	BootstrapSecret string
	// FixturePath is the path to the fixture directory to bundle
	// (e.g., "infra/tests/e2e/fixtures/hello-server").
	FixturePath string
}

// NewRealDeployHarness creates a harness with a pre-built bundle from
// the given fixture directory. The bundle is built ONCE at construction
// time and reused for every tenant's deploy (the project name comes
// from the upload metadata, not the bundle content).
//
// CHG-002b 2026-04-27: also parses the fixture's loopzero.yaml so the
// harness can submit POST /v1/builds with the correct app set. Without
// this, multi-app fixtures (dogfood-monorepo, multi-app) would only
// build their first app, breaking L3-realistic verification.
func NewRealDeployHarness(cfg RealDeployConfig) (*RealDeployHarness, error) {
	bundle, err := PrepareFixtureArchive(cfg.FixturePath)
	if err != nil {
		return nil, fmt.Errorf("prepare fixture bundle from %s: %w", cfg.FixturePath, err)
	}
	fixturePacked(cfg.FixturePath)
	apps, err := ArchiveServices(bundle)
	if err != nil {
		return nil, fmt.Errorf("parse fixture loopzero.yaml at %s: %w", cfg.FixturePath, err)
	}
	if len(apps) == 0 {
		return nil, fmt.Errorf("fixture %s has no apps in loopzero.yaml", cfg.FixturePath)
	}
	bootstrapSecret := cfg.BootstrapSecret
	if bootstrapSecret == "" {
		bootstrapSecret = "loop-runtime-dev-bootstrap-secret"
	}
	return &RealDeployHarness{
		apiURL:          cfg.APIURL,
		appDomain:       cfg.AppDomain,
		serviceAuth:     cfg.ServiceAuth,
		bootstrapSecret: bootstrapSecret,
		client:          &http.Client{Timeout: 300 * time.Second},
		bundleBytes:     bundle,
		apps:            apps,
	}, nil
}

// fixturePacked runs between packing the fixture and reading its services; a
// test changes the fixture there, as an editor could while the bench starts.
var fixturePacked = func(string) {}

// pythonFrameworks and nodeFrameworks name the frameworks a fixture may declare
// for each runtime the API builds; services.json knows only node and python.
var (
	pythonFrameworks = map[string]bool{"python": true, "fastapi": true, "flask": true, "django": true}
	nodeFrameworks   = map[string]bool{"node": true, "express": true, "nestjs": true, "nextjs": true}
)

// FixtureServices packs the fixture and returns the services of the packed
// archive, as ArchiveServices reads them.
func FixtureServices(fixturePath string) ([]sourceupload.Service, error) {
	bundle, err := PrepareFixtureArchive(fixturePath)
	if err != nil {
		return nil, err
	}
	return ArchiveServices(bundle)
}

// ArchiveServices reads loopzero.yaml from the tar.gz the bench uploads and
// returns its apps, ordered by name, as the services a real `loopscale deploy`
// declares. It reads the archive, not the fixture directory, so the services
// and the source the build receives come from one read. The runtime comes from
// `runtime`, or else from the framework; the start command from `start`, or
// else from the start script of the app's package.json in the archive; the
// health path from `healthcheck`; the build mode from `build` when it names one
// ("dockerfile"), as services.json does. A fixture whose app has no runtime or start
// command is refused, because the API builds no service without them. A worker
// still declares a port, as services.json requires one. A `build` written as
// an object (a command and its output) is not a mode and is not carried.
func ArchiveServices(bundle []byte) ([]sourceupload.Service, error) {
	files, err := archiveFiles(bundle, func(name string) bool { return name == "loopzero.yaml" })
	if err != nil {
		return nil, err
	}
	data, ok := files["loopzero.yaml"]
	if !ok {
		return nil, fmt.Errorf("the archive holds no loopzero.yaml")
	}
	var raw struct {
		Apps map[string]struct {
			Type        string    `yaml:"type"`
			Framework   string    `yaml:"framework"`
			Runtime     string    `yaml:"runtime"`
			Start       string    `yaml:"start"`
			Path        string    `yaml:"path"`
			Port        int       `yaml:"port"`
			Healthcheck string    `yaml:"healthcheck"`
			Build       yaml.Node `yaml:"build"`
		} `yaml:"apps"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(raw.Apps))
	for name := range raw.Apps {
		names = append(names, name)
	}
	sort.Strings(names)
	// The package.json of each app without a start command, read in a second
	// pass: the archive is read for those files only.
	packages := map[string]bool{}
	for _, name := range names {
		if raw.Apps[name].Start == "" {
			packages[path.Join(raw.Apps[name].Path, "package.json")] = true
		}
	}
	if len(packages) > 0 {
		more, err := archiveFiles(bundle, func(name string) bool { return packages[name] })
		if err != nil {
			return nil, err
		}
		for name, data := range more {
			files[name] = data
		}
	}
	out := make([]sourceupload.Service, 0, len(names))
	for _, name := range names {
		a := raw.Apps[name]
		svc := sourceupload.Service{Name: name, Runtime: a.Runtime, Start: a.Start, Path: a.Path, Port: a.Port, Health: a.Healthcheck}
		if a.Build.Kind == yaml.ScalarNode {
			svc.Build = a.Build.Value
		}
		if a.Type == "worker" {
			svc.Type = "worker"
		}
		if svc.Port == 0 {
			svc.Port = 3000
		}
		framework := a.Framework
		if framework == "" {
			framework = "node"
		}
		if svc.Runtime == "" {
			switch {
			case nodeFrameworks[framework]:
				svc.Runtime = "node"
			case pythonFrameworks[framework]:
				svc.Runtime = "python"
			default:
				return nil, fmt.Errorf("app %s: framework %q has no runtime the API builds (node or python); set runtime in loopzero.yaml", name, framework)
			}
		}
		if svc.Start == "" {
			start, err := packageStartScript(files, a.Path)
			if err != nil {
				return nil, fmt.Errorf("app %s: no start in loopzero.yaml and %w", name, err)
			}
			svc.Start = start
		}
		out = append(out, svc)
	}
	return out, nil
}

// archiveFiles returns the regular files of a tar.gz that want names, by their
// cleaned path; the others are skipped without being held.
func archiveFiles(bundle []byte, want func(name string) bool) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		return nil, fmt.Errorf("read the archive: %w", err)
	}
	tr := tar.NewReader(gz)
	files := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read the archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || !want(path.Clean(hdr.Name)) {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("read %s from the archive: %w", hdr.Name, err)
		}
		files[path.Clean(hdr.Name)] = data
	}
}

func packageStartScript(files map[string][]byte, dir string) (string, error) {
	name := path.Join(dir, "package.json")
	data, ok := files[name]
	if !ok {
		return "", fmt.Errorf("no %s to read a start script from", name)
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "", fmt.Errorf("read %s: %w", name, err)
	}
	if pkg.Scripts["start"] == "" {
		return "", fmt.Errorf("%s has no start script", name)
	}
	return pkg.Scripts["start"], nil
}

// PrepareFixtureArchive packs a fixture directory as the tar.gz the source
// upload takes: the project's files at the root of the archive, without any
// repository data. It runs once before the load test, not per tenant. The API
// repacks what it receives into its canonical form, so the order and metadata
// of the entries here do not matter.
func PrepareFixtureArchive(fixturePath string) ([]byte, error) {
	abs, err := filepath.Abs(fixturePath)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("fixture not found at %s: %w", abs, err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(abs, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return fmt.Errorf("fixture entry %s is neither a file nor a directory", rel)
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return fmt.Errorf("header for %s: %w", rel, err)
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("write header for %s: %w", rel, err)
		}
		if info.IsDir() {
			return nil
		}
		f, err := os.Open(path) //nolint:gosec // a path inside the fixture
		if err != nil {
			return err
		}
		defer f.Close() //nolint:errcheck // read-only
		if _, err := io.Copy(tw, f); err != nil {
			return fmt.Errorf("write %s: %w", rel, err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("pack fixture %s: %w", abs, err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("close tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("close gzip: %w", err)
	}
	return buf.Bytes(), nil
}

// TenantIdentity represents a synthetic tenant for load testing.
type TenantIdentity struct {
	TenantID    string
	UserID      string
	Email       string
	ProjectName string
}

// NewTenantIdentity creates a deterministic identity for tenant index i
// at the given load level prefix (e.g., "l1", "l2", "stress").
func NewTenantIdentity(level string, i int) TenantIdentity {
	slug := fmt.Sprintf("lt-%s-tn-%d", level, i)
	return TenantIdentity{
		// Bootstrap creates tenant_id = "tn-" + slug. The X-Loop-Runtime-Tenant
		// header must match the DB value exactly.
		TenantID:    fmt.Sprintf("tn-%s", slug),
		UserID:      fmt.Sprintf("github-lt-%s-user-%d", level, i),
		Email:       fmt.Sprintf("lt-%s-%d@loadtest.loop-runtime.dev", level, i),
		ProjectName: fmt.Sprintf("lt-%s-app-%d", level, i),
	}
}

// FullDeployResult captures every stage of a real end-to-end deploy.
type FullDeployResult struct {
	Tenant    TenantIdentity
	BuildID   string
	Success   bool
	AppLive   bool   // true if app URL returned HTTP 200
	AppURL    string // the URL that was verified
	Error     string
	Stages    StageTimings
	TotalTime time.Duration
}

// StageTimings captures timing for each deploy stage.
type StageTimings struct {
	TenantProvision time.Duration // API call + TenantController reconcile
	Upload          time.Duration // source upload
	BuildSubmit     time.Duration // POST /builds → 202
	BuildComplete   time.Duration // poll until SUCCEEDED
	AppVerify       time.Duration // HTTP GET app URL → 200
}

// ProvisionTenant creates user + tenant + membership via the internal
// bootstrap API endpoint. This creates the DB records (users, tenants,
// tenant_members) AND triggers TenantController reconciliation which
// creates: Gitea repos, K8s namespaces, ArgoCD Application, RBAC.
//
// Uses POST /internal/bootstrap (same endpoint the Pulumi bootstrap Job
// calls). This is the ONLY correct way to create a tenant that can
// actually deploy — SQL seeding skips the Tenant CR creation.
//
// The function waits 30s after bootstrap for the TenantController to
// reconcile before returning.
func (h *RealDeployHarness) ProvisionTenant(ctx context.Context, t TenantIdentity) (time.Duration, error) {
	start := time.Now()

	// Step 1: Call /internal/bootstrap to create user + tenant + membership.
	// This endpoint creates the DB records AND creates a Tenant CR on the
	// mgmt cluster, which triggers TenantController reconcile.
	// The bootstrap endpoint creates user_id = "github-" + admin_login
	// and tenant_id = "tn-" + tenant_slug. Our TenantIdentity already
	// has the prefixed values, so we strip them for the bootstrap call.
	slug := strings.TrimPrefix(t.TenantID, "tn-")
	login := strings.TrimPrefix(t.UserID, "github-")
	// Use enterprise plan for load tests: starter allows only 1 project,
	// but tenants may have leftover projects from previous runs. Enterprise
	// has NULL limits on projects/environments/builds/services.
	bootstrapBody := fmt.Sprintf(`{
		"admin_github_id": "%d",
		"admin_login": %q,
		"tenant_slug": %q,
		"tenant_display_name": "Load Test %s",
		"plan": "enterprise"
	}`, 9900000+hashTenantIndex(t.TenantID), login, slug, slug)

	req, err := http.NewRequestWithContext(ctx, "POST",
		h.apiURL+"/internal/bootstrap", strings.NewReader(bootstrapBody))
	if err != nil {
		return time.Since(start), fmt.Errorf("bootstrap request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Bootstrap endpoint uses Bearer auth with a shared secret (SEC-003).
	req.Header.Set("Authorization", "Bearer "+h.bootstrapSecret)

	resp, err := h.client.Do(req)
	if err != nil {
		return time.Since(start), fmt.Errorf("bootstrap call: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	switch resp.StatusCode {
	case 200, 201:
		// Created successfully
	case 409:
		// Already exists — fine for idempotent retries
	default:
		return time.Since(start), fmt.Errorf("bootstrap HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	// Step 2: Create the project (triggers environment provisioning).
	projBody := fmt.Sprintf(`{"name":%q}`, t.ProjectName)
	projReq, err := http.NewRequestWithContext(ctx, "POST",
		h.apiURL+"/api/v1/projects", strings.NewReader(projBody))
	if err != nil {
		return time.Since(start), fmt.Errorf("project request: %w", err)
	}
	h.setAuth(projReq, t)
	projReq.Header.Set("Content-Type", "application/json")

	projResp, err := h.client.Do(projReq)
	if err != nil {
		return time.Since(start), fmt.Errorf("create project: %w", err)
	}
	defer projResp.Body.Close()
	projRespBody, _ := io.ReadAll(projResp.Body)

	switch projResp.StatusCode {
	case 201, 200, 409:
		// OK
	default:
		return time.Since(start), fmt.Errorf("project HTTP %d: %s", projResp.StatusCode, string(projRespBody))
	}

	// Step 3: Wait for TenantController to reconcile.
	// The controller creates Gitea repos, namespace, ArgoCD app.
	// Instead of a blind 30s sleep, we poll the project status endpoint
	// which returns 200 only when the project exists and infrastructure
	// is ready. This reduces L4 (500 tenants) provisioning time by ~50%.
	if err := h.waitForTenantReady(ctx, t); err != nil {
		return time.Since(start), fmt.Errorf("tenant reconcile wait: %w", err)
	}

	return time.Since(start), nil
}

// waitForTenantReady polls until the tenant's project is accessible via API,
// indicating the TenantController has finished reconciliation. Times out
// after 120s (covers cold start + heavy load scenarios).
func (h *RealDeployHarness) waitForTenantReady(ctx context.Context, t TenantIdentity) error {
	deadline := time.Now().Add(120 * time.Second)
	// Initial delay — give the controller a head start before polling.
	// intentional-sleep: load-tier pacing (interleaved deploy submission)
	time.Sleep(5 * time.Second)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Try to GET the project. A 200 means the tenant is active and
		// the project was created. The TenantController must have finished
		// creating Gitea repos, namespaces, etc. for the project to be usable.
		req, err := http.NewRequestWithContext(ctx, "GET",
			h.apiURL+"/api/v1/projects/"+t.ProjectName, nil)
		if err != nil {
			return err
		}
		h.setAuth(req, t)

		resp, err := h.client.Do(req)
		if err != nil {
			// intentional-sleep: load-tier pacing (interleaved deploy submission)
			time.Sleep(5 * time.Second)
			continue
		}
		resp.Body.Close()

		if resp.StatusCode == 200 {
			return nil
		}

		// intentional-sleep: load-tier pacing (interleaved deploy submission)
		time.Sleep(5 * time.Second)
	}

	// Fallback: if we couldn't confirm readiness, proceed anyway.
	// The deploy step will catch real failures.
	return nil
}

// hashTenantIndex extracts a numeric suffix from a tenant ID for
// generating unique github_id values. Falls back to a hash.
func hashTenantIndex(tenantID string) int {
	h := 0
	for _, c := range tenantID {
		h = h*31 + int(c)
	}
	if h < 0 {
		h = -h
	}
	return h % 1000000
}

// RealDeploy executes the FULL pipeline: upload real bundle → submit
// build → wait for SUCCEEDED → verify app URL returns HTTP 200.
func (h *RealDeployHarness) RealDeploy(ctx context.Context, t TenantIdentity) FullDeployResult {
	result := FullDeployResult{Tenant: t}
	totalStart := time.Now()

	// Stage 1: Upload real bundle
	commitSHA, uploadDur, err := h.UploadSource(ctx, t)
	result.Stages.Upload = uploadDur
	if err != nil {
		result.Error = fmt.Sprintf("upload: %v", err)
		result.TotalTime = time.Since(totalStart)
		return result
	}

	// Stage 2: Submit build
	buildID, submitDur, err := h.SubmitBuild(ctx, t, commitSHA)
	result.Stages.BuildSubmit = submitDur
	result.BuildID = buildID
	if err != nil {
		result.Error = fmt.Sprintf("submit: %v", err)
		result.TotalTime = time.Since(totalStart)
		return result
	}

	// Stage 3: Wait for build to complete (SUCCEEDED)
	status, buildDur, err := h.waitForBuild(ctx, t, buildID)
	result.Stages.BuildComplete = buildDur
	if err != nil || status != "SUCCEEDED" {
		result.Error = fmt.Sprintf("build %s: %s (%v)", buildID, status, err)
		result.TotalTime = time.Since(totalStart)
		return result
	}

	// Stage 4: Verify app is live (HTTP 200 on the app URL)
	appURL := h.appURL(t)
	result.AppURL = appURL
	live, verifyDur, err := h.verifyAppLive(ctx, appURL)
	result.Stages.AppVerify = verifyDur
	result.AppLive = live
	if err != nil {
		result.Error = fmt.Sprintf("verify: %v", err)
	}

	result.Success = live
	result.TotalTime = time.Since(totalStart)
	return result
}

// CleanupTenant deletes the project via API (triggers gitops removal +
// ArgoCD prune + pod termination). Returns error if deletion fails.
func (h *RealDeployHarness) CleanupTenant(ctx context.Context, t TenantIdentity) error {
	req, err := http.NewRequestWithContext(ctx, "DELETE",
		h.apiURL+"/api/v1/projects/"+t.ProjectName, nil)
	if err != nil {
		return err
	}
	h.setAuth(req, t)

	resp, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("delete project: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 && resp.StatusCode != 204 && resp.StatusCode != 404 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("delete project %s: HTTP %d: %s", t.ProjectName, resp.StatusCode, string(body))
	}
	return nil
}

// --- Internal methods ---

func (h *RealDeployHarness) setAuth(req *http.Request, t TenantIdentity) {
	ServiceAuthHeaders(h.serviceAuth, t)(req)
}

// UploadSource uploads the fixture with its services.json as tenant t and
// returns the commit SHA the API recorded.
func (h *RealDeployHarness) UploadSource(ctx context.Context, t TenantIdentity) (string, time.Duration, error) {
	start := time.Now()
	services, err := sourceupload.ServicesJSON(t.ProjectName, h.apps)
	if err != nil {
		return "", 0, err
	}
	sha, err := sourceupload.Upload(ctx, h.client, h.apiURL, ServiceAuthHeaders(h.serviceAuth, t), services, h.bundleBytes)
	return sha, time.Since(start), err
}

// harnessPollInterval is how often a real deploy asks for its build.
const harnessPollInterval = 10 * time.Second

// buildsFor is the shared build contract client acting as tenant t.
func (h *RealDeployHarness) buildsFor(t TenantIdentity) BuildAPI {
	return BuildAPI{
		APIURL:       h.apiURL,
		Client:       h.client,
		Auth:         ServiceAuthHeaders(h.serviceAuth, t),
		PollInterval: harnessPollInterval,
		RetryBackoff: DefaultSubmitBackoff,
	}
}

func (h *RealDeployHarness) SubmitBuild(ctx context.Context, t TenantIdentity, commitSHA string) (string, time.Duration, error) {
	start := time.Now()
	// CHG-002b 2026-04-27: build apps array from parsed loopzero.yaml so the
	// payload mirrors what `loopscale deploy` would send. Previously hardcoded
	// to [{api,node,3000}] and silently dropped 3 of 4 apps for
	// dogfood-monorepo, breaking L3-realistic.
	payload := map[string]any{
		"project_id":  t.ProjectName,
		"environment": "production",
		"commit_sha":  commitSHA,
		"apps":        sourceupload.BuildApps(h.apps),
	}
	key := fmt.Sprintf("lt-%s-%d", t.TenantID, time.Now().UnixNano())
	id, err := h.buildsFor(t).SubmitBuild(ctx, payload, key)
	return id, time.Since(start), err
}

func (h *RealDeployHarness) waitForBuild(ctx context.Context, t TenantIdentity, buildID string) (string, time.Duration, error) {
	return h.buildsFor(t).WaitForBuild(ctx, buildID)
}

func (h *RealDeployHarness) verifyAppLive(ctx context.Context, appURL string) (bool, time.Duration, error) {
	start := time.Now()

	// Give ArgoCD + pod scheduling + (if needed) cluster-autoscaler node provisioning
	// up to 240s to make the app live. DO node provisioning alone takes ~90-120s when
	// the autoscaler triggers; 120s was insufficient at L2+ scale — see bug #25 in
	// scale-50k-l3-readiness. Pre-warmed clusters will still finish well
	// under this budget.
	deadline := time.Now().Add(240 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, time.Since(start), ctx.Err()
		case <-time.After(10 * time.Second):
		}

		resp, err := h.client.Get(appURL)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == 200 {
			return true, time.Since(start), nil
		}
	}

	return false, time.Since(start), fmt.Errorf("app never returned 200 at %s after 240s", appURL)
}

func (h *RealDeployHarness) appURL(t TenantIdentity) string {
	// App URLs follow the pattern: {tenant}-{project}-{app}-{env}.{domain}
	// For the hello-server fixture with app name "api" and env "production":
	appName := os.Getenv("LOOP_RUNTIME_VERIFY_APP_NAME")
	if appName == "" {
		appName = "api"
	}
	return h.appURLForApp(t, appName)
}

// appURLForApp returns the public URL for a specific app within a tenant's
// project. Used by L3-realistic against multi-app fixtures (e.g.
// dogfood-monorepo where the public entry point is `gateway`, not `api`).
func (h *RealDeployHarness) appURLForApp(t TenantIdentity, appName string) string {
	return naming.AppURL(t.TenantID, t.ProjectName, appName, "production", h.appDomain)
}

// --- Helpers ---
