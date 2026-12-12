// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// Every Argo CD Application of a tenant syncs the same GitOps repository at
// main, each from its own path. These tests cover a release whose commit is
// followed by a push of another project before the release is activated
// (#447).

// fakeGitOpsRepo is a tenant GitOps repository: each commit is a snapshot of
// every path's manifests.
type fakeGitOpsRepo struct {
	head    map[string]string
	commits map[string]map[string]string
	readErr error
	reads   int
}

func newFakeGitOpsRepo() *fakeGitOpsRepo {
	return &fakeGitOpsRepo{head: map[string]string{}, commits: map[string]map[string]string{}}
}

// push writes the manifests of one project and environment and records the
// resulting tree under sha.
func (g *fakeGitOpsRepo) push(sha, projectID, env, manifests string) {
	g.head[env+"/"+projectID] = manifests
	tree := make(map[string]string, len(g.head))
	for path, content := range g.head {
		tree[path] = content
	}
	g.commits[sha] = tree
}

func (g *fakeGitOpsRepo) GetManifestsAtCommit(_ context.Context, _, projectID, env, commitSHA string) ([]byte, error) {
	g.reads++
	if g.readErr != nil {
		return nil, g.readErr
	}
	tree, ok := g.commits[commitSHA]
	if !ok {
		return nil, fmt.Errorf("unknown commit %s", commitSHA)
	}
	content, ok := tree[env+"/"+projectID]
	if !ok {
		return nil, fmt.Errorf("manifests not found at commit %s", commitSHA)
	}
	return []byte(content), nil
}

func sharedRepoRelease(id, projectID, commit string) *db.Release {
	return &db.Release{
		ID: id, BuildID: "build-" + id, TenantID: "tn-1", ProjectID: projectID,
		Environment: "production", Status: string(statemachine.ReleasePending),
		CreatedAt: time.Now().Add(-time.Second), GitCommit: commit,
		Apps: json.RawMessage(`[{"name":"api","rendering":"container"}]`),
	}
}

func newSharedRepoLoop(client *verifySyncClient, repo *fakeGitOpsRepo, releases ...*db.Release) (*ReleaseConvergenceLoop, *fakeConvergenceReleaseStore) {
	rs := newFakeConvergenceReleaseStore()
	for _, rel := range releases {
		rs.releases[rel.ID] = rel
	}
	loop := NewReleaseConvergenceLoop(rs, newFakeConvergenceEnvTargetStore(), client,
		&fakeConvergenceLocker{}, &fakeConvergenceEventStore{}, "example.com", "", slog.Default(),
		ReleaseConvergenceLoopConfig{SyncTimeout: 5 * time.Minute})
	loop.WithManifestReader(repo)
	return loop, rs
}

func TestReleasesOfTwoProjectsCommittedBackToBackBothActivate(t *testing.T) {
	repo := newFakeGitOpsRepo()
	repo.push("sha-a", "project-a", "production", "image: a:v2")
	repo.push("sha-b", "project-b", "production", "image: b:v7")
	relA := sharedRepoRelease("rel-a", "project-a", "sha-a")
	relB := sharedRepoRelease("rel-b", "project-b", "sha-b")
	// Both Applications follow main, whose head is now B's commit.
	client := &verifySyncClient{synced: true, healthy: true, revision: "sha-b"}
	loop, rs := newSharedRepoLoop(client, repo, relA, relB)

	loop.verifyRelease(context.Background(), relA)
	loop.verifyRelease(context.Background(), relB)

	for _, id := range []string{relA.ID, relB.ID} {
		if got := rs.getStatus(id); got != string(statemachine.ReleaseSyncCompleted) {
			t.Errorf("release %s status event = %q, want SyncCompleted", id, got)
		}
	}
	if client.triggers != 0 {
		t.Errorf("triggers = %d, want 0: the release's manifests are the ones synced", client.triggers)
	}
}

func TestReleaseWhosePathChangedAfterItsCommitIsNotActivated(t *testing.T) {
	repo := newFakeGitOpsRepo()
	repo.push("sha-a1", "project-a", "production", "image: a:v1")
	repo.push("sha-a2", "project-a", "production", "image: a:v2")
	older := sharedRepoRelease("rel-a1", "project-a", "sha-a1")
	client := &verifySyncClient{synced: true, healthy: true, revision: "sha-a2"}
	loop, rs := newSharedRepoLoop(client, repo, older)

	loop.verifyRelease(context.Background(), older)

	if got := rs.getStatus(older.ID); got != "" {
		t.Errorf("status event = %q, want none: another deploy of the same path is what runs", got)
	}
	if client.triggers != 1 {
		t.Errorf("triggers = %d, want 1", client.triggers)
	}
}

func TestReleaseWaitsWhenTheGitOpsManifestsCannotBeRead(t *testing.T) {
	repo := newFakeGitOpsRepo()
	repo.push("sha-a", "project-a", "production", "image: a:v2")
	repo.push("sha-b", "project-b", "production", "image: b:v7")
	repo.readErr = errors.New("gitea unavailable")
	rel := sharedRepoRelease("rel-a", "project-a", "sha-a")
	client := &verifySyncClient{synced: true, healthy: true, revision: "sha-b"}
	loop, rs := newSharedRepoLoop(client, repo, rel)

	loop.verifyRelease(context.Background(), rel)

	if got := rs.getStatus(rel.ID); got != "" {
		t.Errorf("status event = %q, want none while the manifests cannot be compared", got)
	}
	if repo.reads == 0 {
		t.Error("the loop never asked the GitOps repository for the manifests")
	}
}

func TestReleaseWithoutManifestsAtTheSyncedRevisionIsNotActivated(t *testing.T) {
	repo := newFakeGitOpsRepo()
	repo.push("sha-b", "project-b", "production", "image: b:v7")
	repo.push("sha-a", "project-a", "production", "image: a:v2")
	rel := sharedRepoRelease("rel-a", "project-a", "sha-a")
	// Argo CD still runs an older head, from before A's path existed.
	client := &verifySyncClient{synced: true, healthy: true, revision: "sha-b"}
	loop, rs := newSharedRepoLoop(client, repo, rel)

	loop.verifyRelease(context.Background(), rel)

	if got := rs.getStatus(rel.ID); got != "" {
		t.Errorf("status event = %q, want none: the synced revision lacks the release's manifests", got)
	}
}
