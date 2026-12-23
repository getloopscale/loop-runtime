// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package registrycleanup deletes the tenant image repositories of deleted projects and
// teams (#1018). Each build pushes to <prefix>/<tenant>/<project>-<app>, and ECR creates the
// repository on the first push; nothing deleted one, so on staging they filled the emulated
// registry until every new account's build was refused with 413, and on AWS they would keep
// their storage forever.
//
// A project's deletion deletes its repositories as one of its steps. Repositories of a team
// purge, and any the sweep finds for projects the database confirms deleted, go through a
// queue the Loop drains.
package registrycleanup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
)

// RepositoryAPI is the ECR call the package makes.
type RepositoryAPI interface {
	DeleteRepository(ctx context.Context, in *ecr.DeleteRepositoryInput, opts ...func(*ecr.Options)) (*ecr.DeleteRepositoryOutput, error)
}

// ECRRepositories deletes tenant repositories of the ECR registry under Prefix.
type ECRRepositories struct {
	API RepositoryAPI
	// Prefix is the registry's path (PrefixOf of LOOP_RUNTIME's REGISTRY_URL), e.g.
	// loop-runtime-tenants; "" when the registry URL has no path.
	Prefix string
}

// NewECRFromEnvironment returns the deleter with the default AWS configuration: the pod's
// IRSA role, AWS_REGION, and AWS_ENDPOINT_URL when it is set (the AWS emulator on staging).
func NewECRFromEnvironment(ctx context.Context, registryURL string) (ECRRepositories, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return ECRRepositories{}, fmt.Errorf("load AWS configuration for the tenant registry: %w", err)
	}
	return ECRRepositories{API: ecr.NewFromConfig(cfg), Prefix: PrefixOf(registryURL)}, nil
}

// PrefixOf is the repository path of a registry URL: what follows the host.
func PrefixOf(registryURL string) string {
	url := strings.TrimSuffix(registryURL, "/")
	if i := strings.Index(url, "/"); i >= 0 {
		return url[i+1:]
	}
	return ""
}

// DeleteRepository deletes the repository at path (<tenant>/<project>-<app>) with its
// images. found is false when it was already gone, which is not an error: a retry, or a
// repository ECR never created because no push reached it.
func (e ECRRepositories) DeleteRepository(ctx context.Context, path string) (found bool, err error) {
	if err := checkTenantPath(path); err != nil {
		return false, err
	}
	name := path
	if e.Prefix != "" {
		name = e.Prefix + "/" + path
	}
	_, err = e.API.DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(name), Force: true})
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

// checkTenantPath refuses a path that is not exactly <tenant>/<name>, so no value read from
// the database can name a repository outside the tenant's.
func checkTenantPath(path string) error {
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.Contains(path, "..") {
		return fmt.Errorf("tenant repository path %q is not <tenant>/<project>-<app>", path)
	}
	return nil
}

// ProjectRepositoryLister lists the repositories a project's builds pushed to, leaving out
// any a build of another live project also pushed to.
// ProjectBuildsWithoutApps counts the project's own succeeded builds that pushed to a
// repository no path names.
type ProjectRepositoryLister interface {
	ProjectRegistryRepositories(ctx context.Context, tenantID, projectName, projectID string) ([]string, error)
	ProjectBuildsWithoutApps(ctx context.Context, tenantID, projectName, projectID string) (int, error)
}

// ProjectRegistry is the registry step of a project deletion (projects.ProjectDeleteRegistry).
type ProjectRegistry struct {
	Lister       ProjectRepositoryLister
	Repositories Repositories
}

// RepositoriesOf lists the project's repositories.
func (p ProjectRegistry) RepositoriesOf(ctx context.Context, tenantID, projectName, projectID string) ([]string, error) {
	return p.Lister.ProjectRegistryRepositories(ctx, tenantID, projectName, projectID)
}

// UnnamedPushes counts the project's own succeeded builds that pushed to a repository no path names.
func (p ProjectRegistry) UnnamedPushes(ctx context.Context, tenantID, projectName, projectID string) (int, error) {
	return p.Lister.ProjectBuildsWithoutApps(ctx, tenantID, projectName, projectID)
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
