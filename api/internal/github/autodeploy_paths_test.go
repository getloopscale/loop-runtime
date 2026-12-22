// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package github

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/sourcearchive"
)

// memorySources is the source registry in memory.
type memorySources struct {
	mu      sync.Mutex
	records map[string]sourcearchive.Record // "tenant/ref"
}

func newMemorySources() *memorySources {
	return &memorySources{records: map[string]sourcearchive.Record{}}
}

func (x *memorySources) Publish(ctx context.Context, tenantID, ref string, rec sourcearchive.Record, store func(context.Context, string) error) error {
	// A fake stores every archive under one object id.
	rec.ObjectID = "00000000-0000-4000-8000-000000000001"
	if err := store(ctx, sourcearchive.ObjectKey(tenantID, rec.Digest, rec.ObjectID)); err != nil {
		return err
	}
	return x.recordArchive(ctx, tenantID, ref, rec)
}

func (m *memorySources) recordArchive(_ context.Context, tenantID, ref string, rec sourcearchive.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[tenantID+"/"+ref] = rec
	return nil
}

func (m *memorySources) Lookup(_ context.Context, tenantID, ref string) (sourcearchive.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[tenantID+"/"+ref]
	if !ok {
		return sourcearchive.Record{}, sourcearchive.ErrNotRecorded
	}
	return rec, nil
}

// recorded is the archive a commit of tenant-1 was recorded under.
func (m *memorySources) recorded(t *testing.T, ref string) sourcearchive.Record {
	t.Helper()
	rec, err := m.Lookup(context.Background(), "tenant-1", ref)
	if err != nil {
		t.Fatalf("no archive recorded for %s: %v", ref, err)
	}
	return rec
}

// newTestDeployer serves a GitHub tarball of the given files and builds a
// deployer that reads it. A config with no registry gets a fresh one.
func newTestDeployer(t *testing.T, loopRuntimeYaml string, cfg AutoDeployConfig) *AutoDeployer {
	t.Helper()
	files := map[string]string{"owner-repo-abc123/main.go": "package main"}
	if loopRuntimeYaml != "" {
		files["owner-repo-abc123/loopzero.yaml"] = loopRuntimeYaml
	}
	server := newGitHubTarballServerWithFiles(t, files)
	t.Cleanup(server.Close)
	appClient := newTestAppClient(t, server)
	appClient.httpClient = redirectingClient(server.URL)
	cfg.AppClient = appClient
	cfg.Logger = slog.Default()
	if cfg.SourceArchives == nil {
		cfg.SourceArchives = newMemorySources()
	}
	return NewAutoDeployer(cfg)
}

const minimalLoopRuntimeYaml = "project: my-app\napps:\n  api:\n    runtime: node\n    start: node server.js\n"

func TestHandlePush_WithoutABuildSubmitterStillStagesTheArchive(t *testing.T) {
	uploader, sources := &fakeObjectUploader{}, newMemorySources()
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: uploader, SourceArchives: sources})

	if err := d.HandlePush(context.Background(), PushRequest{
		RepoFullName: "owner/repo", Branch: "main", CommitSHA: "sha1", InstallationID: 1,
		TenantID: "tenant-1", ProjectName: "my-app",
	}); err != nil {
		t.Fatalf("HandlePush: %v", err)
	}
	rec := sources.recorded(t, "sha1")
	if rec.Origin != sourcearchive.OriginGitHub || rec.CommitSHA != "sha1" {
		t.Errorf("recorded %+v, want a GitHub archive with commit sha1 as provenance", rec)
	}
	if uploader.uploadedKey != sourcearchive.ObjectKey("tenant-1", rec.Digest, rec.ObjectID) {
		t.Errorf("uploaded key = %q, want the key of digest %s", uploader.uploadedKey, rec.Digest)
	}
}

func TestPrepareSourceBundle_StagesAndReturnsLoopRuntimeYaml(t *testing.T) {
	uploader, sources := &fakeObjectUploader{}, newMemorySources()
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: uploader, SourceArchives: sources, SourceBucket: "b"})

	prepared, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha2", 1, "tenant-1")
	y := prepared.Descriptor

	if err != nil {
		t.Fatalf("PrepareSourceBundle: %v", err)
	}
	if y == nil || y.Project != "my-app" {
		t.Errorf("loopzero.yaml = %+v", y)
	}
	rec := sources.recorded(t, "sha2")
	if uploader.uploadedBucket != "b" || uploader.uploadedKey != sourcearchive.ObjectKey("tenant-1", rec.Digest, rec.ObjectID) {
		t.Errorf("uploaded to %s/%s", uploader.uploadedBucket, uploader.uploadedKey)
	}
}

func TestPrepareSourceBundle_WithoutLoopRuntimeYamlStillStages(t *testing.T) {
	sources := newMemorySources()
	d := newTestDeployer(t, "", AutoDeployConfig{ObjectStore: &fakeObjectUploader{}, SourceArchives: sources})

	prepared, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha3", 1, "tenant-1")
	y := prepared.Descriptor

	if err != nil || y != nil {
		t.Fatalf("PrepareSourceBundle = (%+v, %v), want (nil, nil)", y, err)
	}
	sources.recorded(t, "sha3")
}

func TestPrepareSourceBundle_RejectsAnInvalidRepoName(t *testing.T) {
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: &fakeObjectUploader{}})
	if _, err := d.PrepareSourceBundle(context.Background(), "no-slash", "sha", 1, "t"); err == nil {
		t.Fatal("expected an error for a repo name without owner")
	}
}

// Staging runs no Git: a GitHub commit becomes its archive on a host with no
// git binary, which is what the platform's executors are.
func TestStagingACommitNeedsNoGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := exec.LookPath("git"); err == nil {
		t.Fatal("git is still on PATH")
	}
	sources := newMemorySources()
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: &fakeObjectUploader{}, SourceArchives: sources})

	if _, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha4", 1, "tenant-1"); err != nil {
		t.Fatalf("PrepareSourceBundle without git: %v", err)
	}
	sources.recorded(t, "sha4")
}

// With no object storage or no registry a commit has nowhere to become an
// archive a build can resolve: staging fails instead of skipping the upload.
func TestStagingFailsWithoutObjectStorageOrRegistry(t *testing.T) {
	cases := map[string]func(*AutoDeployConfig){
		"no object storage": func(c *AutoDeployConfig) { c.ObjectStore = nil },
		"no registry":       func(c *AutoDeployConfig) { c.SourceArchives = nil },
	}
	for name, unset := range cases {
		t.Run(name, func(t *testing.T) {
			d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: &fakeObjectUploader{}})
			unset(&d.cfg)
			_, err := d.PrepareSourceBundle(context.Background(), "owner/repo", "sha5", 1, "tenant-1")
			if err == nil || !strings.Contains(err.Error(), "required") {
				t.Fatalf("err = %v, want a refusal naming what is required", err)
			}
		})
	}
}

// concurrentUploader is object storage in memory, safe for concurrent use.
type concurrentUploader struct {
	mu   sync.Mutex
	keys []string
}

func (u *concurrentUploader) Upload(_ context.Context, _, key string, data io.Reader) error {
	if _, err := io.Copy(io.Discard, data); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.keys = append(u.keys, key)
	return nil
}

// Two stagings of one commit (a push and a PR preview, or two tenants deploying
// one upstream commit) run at once without sharing a work file, and pack the
// same tree to the same digest.
func TestConcurrentStagingsOfOneCommitDoNotCollide(t *testing.T) {
	sources, uploader := newMemorySources(), &concurrentUploader{}
	d := newTestDeployer(t, minimalLoopRuntimeYaml, AutoDeployConfig{ObjectStore: uploader, SourceArchives: sources})
	tenants := []string{"tenant-a", "tenant-b"}
	errs := make([]error, len(tenants))
	var wg sync.WaitGroup
	for i, tenant := range tenants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = d.PrepareSourceBundle(context.Background(), "owner/repo", "abcdef0123456789", 1, tenant)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("staging failed: %v", err)
		}
	}
	a, errA := sources.Lookup(context.Background(), "tenant-a", "abcdef0123456789")
	b, errB := sources.Lookup(context.Background(), "tenant-b", "abcdef0123456789")
	if errA != nil || errB != nil || a.Archive != b.Archive {
		t.Fatalf("one commit packed to %+v and %+v (%v, %v)", a, b, errA, errB)
	}
	if len(uploader.keys) != 2 || uploader.keys[0] == uploader.keys[1] {
		t.Fatalf("uploads %v, want one per tenant", uploader.keys)
	}
}
