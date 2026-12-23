// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// ProjectTagKey is the owner tag naming the project id a repository belongs to.
const ProjectTagKey = "loopscale:project-id"

// RepositoryAPI is the ECR calls a tenant session makes on its repositories.
type RepositoryAPI interface {
	CreateRepository(ctx context.Context, in *ecr.CreateRepositoryInput, opts ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error)
	ListTagsForResource(ctx context.Context, in *ecr.ListTagsForResourceInput, opts ...func(*ecr.Options)) (*ecr.ListTagsForResourceOutput, error)
	PutLifecyclePolicy(ctx context.Context, in *ecr.PutLifecyclePolicyInput, opts ...func(*ecr.Options)) (*ecr.PutLifecyclePolicyOutput, error)
	DescribeImages(ctx context.Context, in *ecr.DescribeImagesInput, opts ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error)
}

// Lifecycle is the expiry policy every tenant repository carries.
type Lifecycle struct {
	UntaggedExpireDays int
	KeepTaggedCount    int
}

// Repositories creates the tenant repository a build pushes to, before it pushes. ECR is
// the record of who owns a repository: its owner tags name the tenant and the project id,
// and no repository is created on a push.
type Repositories struct {
	Registry naming.TenantRegistry
	// ClientFor returns the ECR client of tenant's own session (Sessions.Provider).
	ClientFor func(tenant string) RepositoryAPI
	Lifecycle Lifecycle
	// KMSKeyARN encrypts the repositories with that key; "" is AES256.
	KMSKeyARN string
	Account   string
	Region    string
}

// Ensure creates the repository of app in tenant's project projectRef, or keeps the one
// that exists when its owner tags name the same tenant and project, and puts the lifecycle
// policy on it. It returns the repository name.
func (r *Repositories) Ensure(ctx context.Context, tenant string, projectRef naming.ProjectRef, app string) (string, error) {
	image, err := r.Registry.Image(tenant, projectRef, app)
	if err != nil {
		return "", err
	}
	name := image.Repository
	api := r.ClientFor(tenant)
	result, err := r.create(ctx, api, tenant, projectRef, name)
	if err != nil {
		metrics.TenantRepositoriesEnsured.WithLabelValues("failed").Inc()
		return "", err
	}
	policy, err := r.lifecyclePolicy()
	if err != nil {
		return "", err
	}
	if _, err := api.PutLifecyclePolicy(ctx, &ecr.PutLifecyclePolicyInput{RepositoryName: aws.String(name), LifecyclePolicyText: aws.String(policy)}); err != nil {
		metrics.TenantRepositoriesEnsured.WithLabelValues("failed").Inc()
		return "", fmt.Errorf("tenantregistry: put the lifecycle policy of %s: %w", name, err)
	}
	metrics.TenantRepositoriesEnsured.WithLabelValues(result).Inc()
	return name, nil
}

func (r *Repositories) create(ctx context.Context, api RepositoryAPI, tenant string, projectRef naming.ProjectRef, name string) (string, error) {
	encryption := &ecrtypes.EncryptionConfiguration{EncryptionType: ecrtypes.EncryptionTypeAes256}
	if r.KMSKeyARN != "" {
		encryption = &ecrtypes.EncryptionConfiguration{EncryptionType: ecrtypes.EncryptionTypeKms, KmsKey: aws.String(r.KMSKeyARN)}
	}
	_, err := api.CreateRepository(ctx, &ecr.CreateRepositoryInput{
		RepositoryName:     aws.String(name),
		ImageTagMutability: ecrtypes.ImageTagMutabilityImmutableWithExclusion,
		// The build cache is pushed under one tag every build of the app moves; every
		// other tag names one build and never moves.
		ImageTagMutabilityExclusionFilters: []ecrtypes.ImageTagMutabilityExclusionFilter{{
			Filter: aws.String(naming.BuildCacheTag), FilterType: ecrtypes.ImageTagMutabilityExclusionFilterTypeWildcard,
		}},
		ImageScanningConfiguration: &ecrtypes.ImageScanningConfiguration{ScanOnPush: true},
		EncryptionConfiguration:    encryption,
		Tags: []ecrtypes.Tag{
			{Key: aws.String(TenantTagKey), Value: aws.String(tenant)},
			{Key: aws.String(ProjectTagKey), Value: aws.String(string(projectRef))},
		},
	})
	var exists *ecrtypes.RepositoryAlreadyExistsException
	switch {
	case err == nil:
		return "created", nil
	case !errors.As(err, &exists):
		return "", fmt.Errorf("tenantregistry: create %s: %w", name, err)
	}
	arn := fmt.Sprintf("arn:aws:ecr:%s:%s:repository/%s", r.Region, r.Account, name)
	out, err := api.ListTagsForResource(ctx, &ecr.ListTagsForResourceInput{ResourceArn: aws.String(arn)})
	if err != nil {
		return "", fmt.Errorf("tenantregistry: %s exists and its owner tags cannot be read: %w", name, err)
	}
	owner := map[string]string{}
	for _, tag := range out.Tags {
		owner[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if owner[TenantTagKey] != tenant || owner[ProjectTagKey] != string(projectRef) {
		return "", fmt.Errorf("tenantregistry: %s exists with owner tags tenant %q, project %q, not tenant %s, project %s: the build will not push into it",
			name, owner[TenantTagKey], owner[ProjectTagKey], tenant, projectRef)
	}
	return "existed", nil
}

func (r *Repositories) lifecyclePolicy() (string, error) {
	type selection struct {
		TagStatus   string `json:"tagStatus"`
		CountType   string `json:"countType"`
		CountUnit   string `json:"countUnit,omitempty"`
		CountNumber int    `json:"countNumber"`
	}
	type rule struct {
		RulePriority int               `json:"rulePriority"`
		Description  string            `json:"description"`
		Selection    selection         `json:"selection"`
		Action       map[string]string `json:"action"`
	}
	if r.Lifecycle.UntaggedExpireDays < 1 || r.Lifecycle.KeepTaggedCount < 1 {
		return "", fmt.Errorf("tenantregistry: lifecycle %+v must expire untagged images after at least a day and keep at least one tagged image", r.Lifecycle)
	}
	policy, err := json.Marshal(map[string][]rule{"rules": {
		{1, fmt.Sprintf("Expire untagged images after %d days", r.Lifecycle.UntaggedExpireDays),
			selection{TagStatus: "untagged", CountType: "sinceImagePushed", CountUnit: "days", CountNumber: r.Lifecycle.UntaggedExpireDays}, map[string]string{"type": "expire"}},
		{2, fmt.Sprintf("Keep the last %d tagged images", r.Lifecycle.KeepTaggedCount),
			selection{TagStatus: "any", CountType: "imageCountMoreThan", CountNumber: r.Lifecycle.KeepTaggedCount}, map[string]string{"type": "expire"}},
	}})
	return string(policy), err
}
