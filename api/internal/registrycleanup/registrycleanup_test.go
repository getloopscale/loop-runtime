// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrycleanup

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type fakeECR struct {
	asked []ecr.DeleteRepositoryInput
	err   error
}

func (f *fakeECR) DeleteRepository(_ context.Context, in *ecr.DeleteRepositoryInput, _ ...func(*ecr.Options)) (*ecr.DeleteRepositoryOutput, error) {
	f.asked = append(f.asked, *in)
	if f.err != nil {
		return nil, f.err
	}
	return &ecr.DeleteRepositoryOutput{}, nil
}

// A tenant repository is deleted with its images, under the registry's prefix.
func TestDeleteRepositoryDeletesItWithItsImages(t *testing.T) {
	api := &fakeECR{}
	repos := ECRRepositories{API: api, Prefix: "loop-runtime-tenants"}

	found, err := repos.DeleteRepository(context.Background(), "tn-1/web-api")

	if err != nil || !found {
		t.Fatalf("DeleteRepository = %v, %v", found, err)
	}
	if len(api.asked) != 1 || aws.ToString(api.asked[0].RepositoryName) != "loop-runtime-tenants/tn-1/web-api" || !api.asked[0].Force {
		t.Fatalf("asked ECR %+v: want loop-runtime-tenants/tn-1/web-api with force", api.asked)
	}
}

// A repository that is already gone is deleted: a retry, or one ECR never created.
func TestDeleteRepositoryThatIsGoneIsDone(t *testing.T) {
	repos := ECRRepositories{API: &fakeECR{err: &ecrtypes.RepositoryNotFoundException{Message: aws.String("not found")}}, Prefix: "loop-runtime-tenants"}

	found, err := repos.DeleteRepository(context.Background(), "tn-1/web-api")

	if err != nil || found {
		t.Fatalf("DeleteRepository of a missing repository = %v, %v; want not found and no error", found, err)
	}
}

func TestDeleteRepositoryReportsARefusal(t *testing.T) {
	repos := ECRRepositories{API: &fakeECR{err: errors.New("AccessDeniedException: not authorized to perform ecr:DeleteRepository")}, Prefix: "p"}

	_, err := repos.DeleteRepository(context.Background(), "tn-1/web-api")

	if err == nil || !strings.Contains(err.Error(), "p/tn-1/web-api") || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("DeleteRepository error %v: want the repository and the cause", err)
	}
}

// A path never leaves the tenant prefix: a value with a dot segment or a leading slash is
// refused before ECR is asked.
func TestDeleteRepositoryRefusesAPathOutsideATenant(t *testing.T) {
	api := &fakeECR{}
	repos := ECRRepositories{API: api, Prefix: "loop-runtime-tenants"}
	for _, path := range []string{"", "/tn-1/web", "tn-1", "../loop-runtime-api", "tn-1/../x", "tn-1/web/extra"} {
		if _, err := repos.DeleteRepository(context.Background(), path); err == nil {
			t.Errorf("path %q was accepted", path)
		}
	}
	if len(api.asked) != 0 {
		t.Errorf("ECR was asked %+v", api.asked)
	}
}

func TestPrefixOfTheRegistryURL(t *testing.T) {
	for url, want := range map[string]string{
		"123456789012.dkr.ecr.us-east-1.amazonaws.com/loop-runtime-preprod-tenants": "loop-runtime-preprod-tenants",
		"172.29.0.1:9597/loop-runtime-tenants/":                                     "loop-runtime-tenants",
		"k3d-loop-runtime-registry:5000":                                            "",
	} {
		if got := PrefixOf(url); got != want {
			t.Errorf("PrefixOf(%q) = %q, want %q", url, got, want)
		}
	}
}

// memoryQueue is the repository queue.
type memoryQueue struct {
	due       []ports.QueuedRegistryRepository
	inUse     map[string]bool
	deleted   []string
	dropped   []string
	deferred  map[string]string
	queued    []string
	sweepable []ports.QueuedRegistryRepository
}

func (q *memoryQueue) ClaimDue(context.Context, int32, time.Duration) ([]ports.QueuedRegistryRepository, error) {
	due := q.due
	q.due = nil
	return due, nil
}
func (q *memoryQueue) InUse(_ context.Context, r ports.QueuedRegistryRepository) (bool, error) {
	return q.inUse[r.RepositoryPath], nil
}
func (q *memoryQueue) MarkDeleted(_ context.Context, r ports.QueuedRegistryRepository) error {
	q.deleted = append(q.deleted, r.RepositoryPath)
	return nil
}
func (q *memoryQueue) Drop(_ context.Context, r ports.QueuedRegistryRepository) error {
	q.dropped = append(q.dropped, r.RepositoryPath)
	return nil
}
func (q *memoryQueue) Defer(_ context.Context, r ports.QueuedRegistryRepository, _ time.Time, lastError string) error {
	if q.deferred == nil {
		q.deferred = map[string]string{}
	}
	q.deferred[r.RepositoryPath] = lastError
	return nil
}
func (q *memoryQueue) SweepCandidates(context.Context, time.Duration, int32) ([]ports.QueuedRegistryRepository, error) {
	return q.sweepable, nil
}
func (q *memoryQueue) Queue(_ context.Context, r ports.QueuedRegistryRepository, _ string) error {
	q.queued = append(q.queued, r.RepositoryPath)
	return nil
}

type recordingRepos struct {
	deleted []string
	missing map[string]bool
	err     error
}

func (r *recordingRepos) DeleteRepository(_ context.Context, path string) (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	r.deleted = append(r.deleted, path)
	return !r.missing[path], nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// The loop deletes what is queued, leaves a repository a live project uses, and defers one
// the registry refuses.
func TestLoopDrainsTheQueue(t *testing.T) {
	q := &memoryQueue{
		due: []ports.QueuedRegistryRepository{
			{RepositoryPath: "tn-1/gone-app", TenantID: "tn-1", Reason: "team"},
			{RepositoryPath: "tn-1/live-app", TenantID: "tn-1", Reason: "sweep"},
		},
		inUse: map[string]bool{"tn-1/live-app": true},
	}
	repos := &recordingRepos{}
	loop := &Loop{Queue: q, Repositories: repos, Logger: quiet()}

	if err := loop.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}

	if strings.Join(repos.deleted, ",") != "tn-1/gone-app" || strings.Join(q.deleted, ",") != "tn-1/gone-app" {
		t.Errorf("deleted %v, marked %v: want only tn-1/gone-app", repos.deleted, q.deleted)
	}
	if strings.Join(q.dropped, ",") != "tn-1/live-app" {
		t.Errorf("dropped %v: want the repository a live project uses", q.dropped)
	}

	q.due = []ports.QueuedRegistryRepository{{RepositoryPath: "tn-1/other-app", TenantID: "tn-1", Reason: "team"}}
	repos.err = errors.New("ThrottlingException")
	if err := loop.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q.deferred["tn-1/other-app"], "ThrottlingException") {
		t.Errorf("deferred %v: want the refusal recorded", q.deferred)
	}
}

// In dry-run mode the sweep only reports what it would delete.
func TestSweepDryRunQueuesNothing(t *testing.T) {
	q := &memoryQueue{sweepable: []ports.QueuedRegistryRepository{{RepositoryPath: "tn-1/gone-app", TenantID: "tn-1", ProjectName: "gone"}}}
	loop := &Loop{Queue: q, Repositories: &recordingRepos{}, DryRun: true, Logger: quiet()}

	found, err := loop.Sweep(context.Background())

	if err != nil || found != 1 {
		t.Fatalf("Sweep = %d, %v; want one candidate", found, err)
	}
	if len(q.queued) != 0 {
		t.Errorf("dry run queued %v", q.queued)
	}

	loop.DryRun = false
	if _, err := loop.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(q.queued, ",") != "tn-1/gone-app" {
		t.Errorf("sweep queued %v, want tn-1/gone-app", q.queued)
	}
}
