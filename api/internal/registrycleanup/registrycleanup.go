// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package registrycleanup deletes the tenant image repositories of deleted projects and
// teams (#1018). A build's repositories are <prefix>/<tenant>/<project id>/<app>, created by
// the API under the tenant's session before the build pushes, and ECR is the record of them:
// the API's role lists the registry, and each tenant's session deletes its own repositories.
//
// A project's deletion deletes its repositories as one of its steps. The sweep queues the
// repositories whose project id no longer exists (a team purge, a deletion that never got to
// them), and the Loop drains the queue.
package registrycleanup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// ListAPI is the call the API's own role makes: listing the registry.
type ListAPI interface {
	DescribeRepositories(ctx context.Context, in *ecr.DescribeRepositoriesInput, opts ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error)
}

// DeleteAPI is the call a tenant's session makes on its own repositories.
type DeleteAPI interface {
	DeleteRepository(ctx context.Context, in *ecr.DeleteRepositoryInput, opts ...func(*ecr.Options)) (*ecr.DeleteRepositoryOutput, error)
}

// Repository is one tenant repository, by its path under the registry prefix.
type Repository struct {
	Path       string // <tenant>/<project id>/<app>
	TenantID   string
	ProjectRef string
	App        string
	CreatedAt  time.Time
}

// ECRRepositories lists and deletes the tenant repositories of the ECR registry under Prefix.
type ECRRepositories struct {
	// List is the API's own client: it may list the registry and read tags, nothing more.
	List ListAPI
	// ClientFor returns the client of tenant's own session (tenantregistry.Sessions), the
	// only identity that may delete that tenant's repositories.
	ClientFor func(tenant string) DeleteAPI
	// Prefix is the registry's path (PrefixOf of REGISTRY_URL), e.g. loop-runtime-tenants.
	Prefix string
}

// PrefixOf is the repository path of a registry URL: what follows the host.
func PrefixOf(registryURL string) string {
	url := strings.TrimSuffix(registryURL, "/")
	if i := strings.Index(url, "/"); i >= 0 {
		return url[i+1:]
	}
	return ""
}

// Repositories lists every tenant repository of the registry, reading every page. A
// repository under the prefix whose name is not <tenant>/<project id>/<app> is left out.
func (e ECRRepositories) Repositories(ctx context.Context) ([]Repository, error) {
	var out []Repository
	var token *string
	for {
		page, err := e.List.DescribeRepositories(ctx, &ecr.DescribeRepositoriesInput{NextToken: token})
		if err != nil {
			return nil, fmt.Errorf("list the tenant repositories: %w", err)
		}
		for _, r := range page.Repositories {
			name := aws.ToString(r.RepositoryName)
			path, ok := strings.CutPrefix(name, e.Prefix+"/")
			if !ok || checkTenantPath(path) != nil {
				continue
			}
			parts := strings.Split(path, "/")
			repo := Repository{Path: path, TenantID: parts[0], ProjectRef: parts[1], App: parts[2]}
			if r.CreatedAt != nil {
				repo.CreatedAt = *r.CreatedAt
			}
			out = append(out, repo)
		}
		if page.NextToken == nil || *page.NextToken == "" {
			return out, nil
		}
		token = page.NextToken
	}
}

// ProjectRepositories lists the paths of the repositories of tenant's project projectRef.
func (e ECRRepositories) ProjectRepositories(ctx context.Context, tenant, projectRef string) ([]string, error) {
	all, err := e.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range all {
		if r.TenantID == tenant && r.ProjectRef == projectRef {
			out = append(out, r.Path)
		}
	}
	return out, nil
}

// DeleteRepository deletes the repository at path (<tenant>/<project id>/<app>) with its
// images, through the tenant's session. found is false when it was already gone, which is
// not an error: a retry.
func (e ECRRepositories) DeleteRepository(ctx context.Context, path string) (found bool, err error) {
	if err := checkTenantPath(path); err != nil {
		return false, err
	}
	tenant := strings.SplitN(path, "/", 2)[0]
	name := e.Prefix + "/" + path
	_, err = e.ClientFor(tenant).DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(name), Force: true})
	var missing *ecrtypes.RepositoryNotFoundException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &missing):
		return false, nil
	default:
		return false, fmt.Errorf("delete the tenant repository %s: %w", name, err)
	}
}

// checkTenantPath refuses a path that is not exactly <tenant>/<project id>/<app>, so no value
// read from the database or the registry can name a repository outside the tenant's.
func checkTenantPath(path string) error {
	parts := strings.Split(path, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" || strings.Contains(path, "..") {
		return fmt.Errorf("tenant repository path %q is not <tenant>/<project id>/<app>", path)
	}
	return nil
}

// ProjectRepositories lists and deletes a project's repositories.
type ProjectRepositories interface {
	ProjectRepositories(ctx context.Context, tenant, projectRef string) ([]string, error)
	DeleteRepository(ctx context.Context, path string) (found bool, err error)
}

// ProjectRegistry is the registry step of a project deletion (projects.ProjectDeleteRegistry).
type ProjectRegistry struct {
	Repositories ProjectRepositories
}

// RepositoriesOf lists the repositories the registry holds under the project's id.
func (p ProjectRegistry) RepositoriesOf(ctx context.Context, tenantID, projectID string) ([]string, error) {
	return p.Repositories.ProjectRepositories(ctx, tenantID, projectID)
}

// DeleteRepository deletes one; a repository already gone counts as deleted.
func (p ProjectRegistry) DeleteRepository(ctx context.Context, path string) error {
	found, err := p.Repositories.DeleteRepository(ctx, path)
	switch {
	case err != nil:
		metrics.RegistryRepositoryDeletions.WithLabelValues(reasonProject, "failed").Inc()
		return err
	case found:
		metrics.RegistryRepositoryDeletions.WithLabelValues(reasonProject, "deleted").Inc()
	default:
		metrics.RegistryRepositoryDeletions.WithLabelValues(reasonProject, "not_found").Inc()
	}
	return nil
}

const reasonProject = "project"
