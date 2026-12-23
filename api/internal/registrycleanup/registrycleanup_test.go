// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrycleanup

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// fakeECR is the registry: the API's role lists it, and each tenant's session deletes.
type fakeECR struct {
	names     []string
	created   map[string]time.Time
	pageSize  int
	asked     []ecr.DeleteRepositoryInput
	deleters  []string
	err       error
	listCalls int
}

func (f *fakeECR) DescribeRepositories(_ context.Context, in *ecr.DescribeRepositoriesInput, _ ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
	f.listCalls++
	start := 0
	if in.NextToken != nil {
		start, _ = strconv.Atoi(*in.NextToken)
	}
	end := min(start+f.pageSize, len(f.names))
	out := &ecr.DescribeRepositoriesOutput{}
	for _, name := range f.names[start:end] {
		created := f.created[name]
		out.Repositories = append(out.Repositories, ecrtypes.Repository{RepositoryName: aws.String(name), CreatedAt: &created})
	}
	if end < len(f.names) {
		out.NextToken = aws.String(strconv.Itoa(end))
	}
	return out, nil
}

type tenantDeleter struct {
	tenant string
	ecr    *fakeECR
}

func (d tenantDeleter) DeleteRepository(_ context.Context, in *ecr.DeleteRepositoryInput, _ ...func(*ecr.Options)) (*ecr.DeleteRepositoryOutput, error) {
	d.ecr.asked = append(d.ecr.asked, *in)
	d.ecr.deleters = append(d.ecr.deleters, d.tenant)
	if d.ecr.err != nil {
		return nil, d.ecr.err
	}
	return &ecr.DeleteRepositoryOutput{}, nil
}

func ecrRepositories(f *fakeECR, prefix string) ECRRepositories {
	if f.pageSize == 0 {
		f.pageSize = 2
	}
	return ECRRepositories{
		List:      f,
		ClientFor: func(tenant string) DeleteAPI { return tenantDeleter{tenant: tenant, ecr: f} },
		Prefix:    prefix,
	}
}

// A tenant repository is deleted with its images, under the registry's prefix, through a
// session of its own tenant: the API's role cannot delete it.
func TestDeleteRepositoryDeletesItWithItsImagesAsItsTenant(t *testing.T) {
	api := &fakeECR{}
	found, err := ecrRepositories(api, "loop-runtime-tenants").DeleteRepository(context.Background(), "tn-1/proj-0a1b2c3d/api")
	if err != nil || !found {
		t.Fatalf("DeleteRepository = %v, %v", found, err)
	}
	if len(api.asked) != 1 || aws.ToString(api.asked[0].RepositoryName) != "loop-runtime-tenants/tn-1/proj-0a1b2c3d/api" || !api.asked[0].Force {
		t.Fatalf("asked ECR %+v: want loop-runtime-tenants/tn-1/proj-0a1b2c3d/api with force", api.asked)
	}
	if strings.Join(api.deleters, ",") != "tn-1" {
		t.Errorf("deleted through the sessions of %v, want tn-1", api.deleters)
	}
}

// A repository that is already gone is deleted: a retry.
func TestDeleteRepositoryThatIsGoneIsDone(t *testing.T) {
	repos := ecrRepositories(&fakeECR{err: &ecrtypes.RepositoryNotFoundException{Message: aws.String("not found")}}, "loop-runtime-tenants")
	found, err := repos.DeleteRepository(context.Background(), "tn-1/proj-0a1b2c3d/api")
	if err != nil || found {
		t.Fatalf("DeleteRepository of a missing repository = %v, %v; want not found and no error", found, err)
	}
}

func TestDeleteRepositoryReportsARefusal(t *testing.T) {
	repos := ecrRepositories(&fakeECR{err: errors.New("AccessDeniedException: not authorized to perform ecr:DeleteRepository")}, "p")
	_, err := repos.DeleteRepository(context.Background(), "tn-1/proj-0a1b2c3d/api")
	if err == nil || !strings.Contains(err.Error(), "p/tn-1/proj-0a1b2c3d/api") || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("DeleteRepository error %v: want the repository and the cause", err)
	}
}

// A path is exactly <tenant>/<project id>/<app>: anything else is refused before ECR is asked.
func TestDeleteRepositoryRefusesAPathOutsideATenant(t *testing.T) {
	api := &fakeECR{}
	repos := ecrRepositories(api, "loop-runtime-tenants")
	for _, path := range []string{"", "/tn-1/proj-0a1b2c3d/api", "tn-1", "tn-1/web-api", "../loop-runtime-api/x", "tn-1/../x", "tn-1/proj-0a1b2c3d/api/extra", "tn-1/proj-0a1b2c3d/"} {
		if _, err := repos.DeleteRepository(context.Background(), path); err == nil {
			t.Errorf("path %q was accepted", path)
		}
	}
	if len(api.asked) != 0 {
		t.Errorf("ECR was asked %+v", api.asked)
	}
}

// ECR is the record of the tenant repositories: the listing reads every page and keeps the
// repositories named <prefix>/<tenant>/<project id>/<app>.
func TestRepositoriesListsTheTenantRepositoriesOfTheRegistry(t *testing.T) {
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	api := &fakeECR{names: []string{
		"loop-runtime-tenants/tn-1/proj-0a1b2c3d/api",
		"loop-runtime-system/loop-runtime-api",
		"loop-runtime-tenants/tn-1/web-api",
		"loop-runtime-tenants/tn-2/proj-11111111/worker",
		"loop-runtime-tenants-other/tn-1/proj-0a1b2c3d/api",
	}, created: map[string]time.Time{"loop-runtime-tenants/tn-2/proj-11111111/worker": created}}
	got, err := ecrRepositories(api, "loop-runtime-tenants").Repositories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Repository{
		{Path: "tn-1/proj-0a1b2c3d/api", TenantID: "tn-1", ProjectRef: "proj-0a1b2c3d", App: "api"},
		{Path: "tn-2/proj-11111111/worker", TenantID: "tn-2", ProjectRef: "proj-11111111", App: "worker", CreatedAt: created},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("Repositories = %+v, want %+v", got, want)
	}
	if api.listCalls != 3 {
		t.Errorf("read %d pages, want all 3", api.listCalls)
	}
	project, err := ecrRepositories(api, "loop-runtime-tenants").ProjectRepositories(context.Background(), "tn-1", "proj-0a1b2c3d")
	if err != nil || strings.Join(project, ",") != "tn-1/proj-0a1b2c3d/api" {
		t.Errorf("ProjectRepositories = %v, %v", project, err)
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
	due      []ports.QueuedRegistryRepository
	inUse    map[string]bool
	deleted  []string
	dropped  []string
	deferred map[string]string
	queued   []string
	live     map[string]bool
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
func (q *memoryQueue) LiveProjects(_ context.Context, refs []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, ref := range refs {
		if q.live[ref] {
			out[ref] = true
		}
	}
	return out, nil
}
func (q *memoryQueue) Queue(_ context.Context, r ports.QueuedRegistryRepository, _ string) error {
	q.queued = append(q.queued, r.RepositoryPath)
	return nil
}

type recordingRepos struct {
	deleted []string
	missing map[string]bool
	err     error
	listed  []Repository
}

func (r *recordingRepos) Repositories(context.Context) ([]Repository, error) {
	return r.listed, nil
}

func (r *recordingRepos) ProjectRepositories(context.Context, string, string) ([]string, error) {
	return nil, nil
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
			{RepositoryPath: "tn-1/proj-gone/app", TenantID: "tn-1", ProjectRef: "proj-gone", Reason: "team"},
			{RepositoryPath: "tn-1/proj-live/app", TenantID: "tn-1", ProjectRef: "proj-live", Reason: "sweep"},
		},
		inUse: map[string]bool{"tn-1/proj-live/app": true},
	}
	repos := &recordingRepos{}
	loop := &Loop{Queue: q, Repositories: repos, Logger: quiet()}

	if err := loop.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}

	if strings.Join(repos.deleted, ",") != "tn-1/proj-gone/app" || strings.Join(q.deleted, ",") != "tn-1/proj-gone/app" {
		t.Errorf("deleted %v, marked %v: want only tn-1/gone-app", repos.deleted, q.deleted)
	}
	if strings.Join(q.dropped, ",") != "tn-1/proj-live/app" {
		t.Errorf("dropped %v: want the repository a live project uses", q.dropped)
	}

	q.due = []ports.QueuedRegistryRepository{{RepositoryPath: "tn-1/proj-other/app", TenantID: "tn-1", Reason: "team"}}
	repos.err = errors.New("ThrottlingException")
	if err := loop.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q.deferred["tn-1/proj-other/app"], "ThrottlingException") {
		t.Errorf("deferred %v: want the refusal recorded", q.deferred)
	}
}

// The sweep queues a repository whose project no longer exists, once it is older than the
// settle time, and leaves one of a live project, one whose deletion is running, and a new one.
// In dry-run mode it only reports what it would queue.
func TestSweepQueuesTheRepositoriesOfProjectsThatAreGone(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour)
	repos := &recordingRepos{listed: []Repository{
		{Path: "tn-1/proj-gone/api", TenantID: "tn-1", ProjectRef: "proj-gone", App: "api", CreatedAt: old},
		{Path: "tn-1/proj-live/api", TenantID: "tn-1", ProjectRef: "proj-live", App: "api", CreatedAt: old},
		{Path: "tn-1/proj-new/api", TenantID: "tn-1", ProjectRef: "proj-new", App: "api", CreatedAt: now.Add(-time.Minute)},
	}}
	q := &memoryQueue{live: map[string]bool{"proj-live": true}}
	loop := &Loop{Queue: q, Repositories: repos, DryRun: true, Logger: quiet(), Now: func() time.Time { return now }}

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
	if strings.Join(q.queued, ",") != "tn-1/proj-gone/api" {
		t.Errorf("sweep queued %v, want tn-1/proj-gone/api", q.queued)
	}
}

// A project deletion deletes the repositories ECR holds under the project's id.
func TestProjectRegistryListsTheProjectsRepositoriesFromTheRegistry(t *testing.T) {
	api := &fakeECR{names: []string{"loop-runtime-tenants/tn-1/proj-0a1b2c3d/api", "loop-runtime-tenants/tn-1/proj-99999999/api"}}
	registry := ProjectRegistry{Repositories: ecrRepositories(api, "loop-runtime-tenants")}
	got, err := registry.RepositoriesOf(context.Background(), "tn-1", "proj-0a1b2c3d")
	if err != nil || strings.Join(got, ",") != "tn-1/proj-0a1b2c3d/api" {
		t.Errorf("RepositoriesOf = %v, %v", got, err)
	}
}

// A queued path of the old <tenant>/<project>-<app> naming can never be deleted as a tenant
// repository: it is dropped from the queue, not retried for ever.
func TestLoopDropsAQueuedPathOfTheOldNaming(t *testing.T) {
	q := &memoryQueue{due: []ports.QueuedRegistryRepository{{RepositoryPath: "tn-a/shop-web", TenantID: "tn-a", Reason: "team"}}}
	repos := &recordingRepos{}
	loop := &Loop{Queue: q, Repositories: repos, Logger: quiet()}

	if err := loop.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}

	if strings.Join(q.dropped, ",") != "tn-a/shop-web" || len(q.deferred) != 0 || len(repos.deleted) != 0 {
		t.Errorf("dropped %v, deferred %v, deleted %v: want the old path dropped and nothing else", q.dropped, q.deferred, repos.deleted)
	}
}
