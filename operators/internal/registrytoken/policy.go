// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws/arn"
)

var (
	// ErrInvalidTenant is returned for a tenant label that is not a DNS label. The label is
	// written into a resource ARN, where "*" or "/" would widen the grant to other tenants.
	ErrInvalidTenant = errors.New("tenant label is not a DNS label")

	// ErrInvalidScope is returned when the partition, region, account or repository prefix
	// the policies are built from is missing or could match more than one value.
	ErrInvalidScope = errors.New("invalid registry token scope")
)

var (
	dnsLabel        = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	partitionName   = regexp.MustCompile(`^aws(-[a-z]+)*$`)
	regionName      = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)
	accountID       = regexp.MustCompile(`^[0-9]{12}$`)
	repositoryLevel = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*$`)
)

// readActions are the ECR actions a signature read needs. All three take a repository ARN.
var readActions = []string{
	"ecr:BatchCheckLayerAvailability",
	"ecr:BatchGetImage",
	"ecr:GetDownloadUrlForLayer",
}

// Scope is where the tenant repositories live: the registry of one account and region,
// under one top-level repository prefix (`<prefix>/<tenant>/<app>`).
type Scope struct {
	Partition        string
	Region           string
	AccountID        string
	RepositoryPrefix string
}

// ScopeFromRoleARN takes the partition and account from the IRSA role the minter runs as:
// the tenant registry lives in the same account as the role that reads it.
func ScopeFromRoleARN(roleARN, region, repositoryPrefix string) (Scope, error) {
	parsed, err := arn.Parse(roleARN)
	if err != nil {
		return Scope{}, fmt.Errorf("%w: role ARN %q: %v", ErrInvalidScope, roleARN, err)
	}
	scope := Scope{Partition: parsed.Partition, Region: region, AccountID: parsed.AccountID, RepositoryPrefix: repositoryPrefix}
	return scope, scope.validate()
}

func (s Scope) validate() error {
	switch {
	case !partitionName.MatchString(s.Partition):
		return fmt.Errorf("%w: partition %q", ErrInvalidScope, s.Partition)
	case !regionName.MatchString(s.Region):
		return fmt.Errorf("%w: region %q", ErrInvalidScope, s.Region)
	case !accountID.MatchString(s.AccountID):
		return fmt.Errorf("%w: account %q", ErrInvalidScope, s.AccountID)
	case !repositoryLevel.MatchString(s.RepositoryPrefix):
		return fmt.Errorf("%w: repository prefix %q must be one repository path level", ErrInvalidScope, s.RepositoryPrefix)
	}
	return nil
}

// ValidateTenant refuses a tenant label that is not a DNS label (RFC 1123, 63 characters).
func ValidateTenant(tenant string) error {
	if !dnsLabel.MatchString(tenant) {
		return fmt.Errorf("%w: %q", ErrInvalidTenant, tenant)
	}
	return nil
}

type policyStatement struct {
	Sid      string
	Effect   string
	Action   []string
	Resource []string
}

type policyDocument struct {
	Version   string
	Statement []policyStatement
}

// SessionPolicy is the inline policy passed to AssumeRoleWithWebIdentity. The session's
// permissions are the intersection of the role's and this policy's, so whatever the role
// allows, the token reads only `<prefix>/<tenant>/*`. GetAuthorizationToken names no
// repository and is the only action on "*".
func (s Scope) SessionPolicy(tenant string) (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	if err := ValidateTenant(tenant); err != nil {
		return "", err
	}
	repositories := fmt.Sprintf("arn:%s:ecr:%s:%s:repository/%s/%s/*", s.Partition, s.Region, s.AccountID, s.RepositoryPrefix, tenant)
	doc := policyDocument{
		Version: "2012-10-17",
		Statement: []policyStatement{
			{Sid: "RegistryLogin", Effect: "Allow", Action: []string{"ecr:GetAuthorizationToken"}, Resource: []string{"*"}},
			{Sid: "ReadTenantRepositories", Effect: "Allow", Action: readActions, Resource: []string{repositories}},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("encode session policy: %w", err)
	}
	return string(raw), nil
}
