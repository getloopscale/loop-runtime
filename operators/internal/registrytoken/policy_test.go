// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func stagingScope() Scope {
	return Scope{
		Partition:        "aws",
		Region:           "us-east-1",
		AccountID:        "000000000000",
		RepositoryPrefix: "loop-runtime-tenants",
	}
}

// The session policy is what makes the token a tenant's: the role reads every tenant
// repository, and the intersection with this policy reads only one tenant's (#56).
func TestSessionPolicy_ReadsOnlyTheTenantsRepositories(t *testing.T) {
	got, err := stagingScope().SessionPolicy("tn-87843fe0d2a3cc6d")
	if err != nil {
		t.Fatalf("SessionPolicy: %v", err)
	}
	want := `{"Version":"2012-10-17","Statement":[` +
		`{"Sid":"RegistryLogin","Effect":"Allow","Action":["ecr:GetAuthorizationToken"],"Resource":["*"]},` +
		`{"Sid":"ReadTenantRepositories","Effect":"Allow","Action":["ecr:BatchCheckLayerAvailability","ecr:BatchGetImage","ecr:GetDownloadUrlForLayer"],` +
		`"Resource":["arn:aws:ecr:us-east-1:000000000000:repository/loop-runtime-tenants/tn-87843fe0d2a3cc6d/*"]}]}`
	if got != want {
		t.Errorf("SessionPolicy =\n%s\nwant\n%s", got, want)
	}
}

// Only GetAuthorizationToken, which names no repository, may use "*". Every action that
// reads an image is bound to the tenant's prefix, with nothing broader.
func TestSessionPolicy_NoWildcardBroaderThanTheTenantPrefix(t *testing.T) {
	raw, err := stagingScope().SessionPolicy("tn-a")
	if err != nil {
		t.Fatalf("SessionPolicy: %v", err)
	}
	var doc struct {
		Statement []struct {
			Action   []string
			Resource []string
		}
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("policy is not JSON: %v", err)
	}
	const tenantPrefix = "arn:aws:ecr:us-east-1:000000000000:repository/loop-runtime-tenants/tn-a/"
	for _, st := range doc.Statement {
		for _, action := range st.Action {
			if strings.Contains(action, "*") {
				t.Errorf("action %q is a wildcard", action)
			}
		}
		if len(st.Action) == 1 && st.Action[0] == "ecr:GetAuthorizationToken" {
			continue
		}
		for _, resource := range st.Resource {
			if !strings.HasPrefix(resource, tenantPrefix) || strings.Contains(strings.TrimPrefix(resource, tenantPrefix), "/") {
				t.Errorf("resource %q of %v reaches beyond %s*", resource, st.Action, tenantPrefix)
			}
			if strings.Count(resource, "*") != 1 || !strings.HasSuffix(resource, "/*") {
				t.Errorf("resource %q has a wildcard other than the trailing one", resource)
			}
		}
	}
}

// The tenant label goes into an ARN. A value with "*", "/" or anything outside a DNS label
// could widen the grant to other tenants, so it is refused before any call is made.
func TestSessionPolicy_RefusesATenantThatIsNotADNSLabel(t *testing.T) {
	for _, tenant := range []string{
		"",
		"*",
		"tn-a/*",
		"tn-a*",
		"../tn-b",
		"TN-A",
		"tn_a",
		"-tn",
		"tn-",
		"tn a",
		`tn"a`,
		strings.Repeat("a", 64),
	} {
		_, err := stagingScope().SessionPolicy(tenant)
		if !errors.Is(err, ErrInvalidTenant) {
			t.Errorf("SessionPolicy(%q) error = %v, want ErrInvalidTenant", tenant, err)
		}
	}
	if _, err := stagingScope().SessionPolicy(strings.Repeat("a", 63)); err != nil {
		t.Errorf("a 63-character tenant is a valid DNS label: %v", err)
	}
}

// The scope comes from flags and the IRSA role ARN; a wildcard or an empty field there would
// widen every tenant's policy at once.
func TestSessionPolicy_RefusesAnIncompleteOrWildcardScope(t *testing.T) {
	for name, mutate := range map[string]func(*Scope){
		"empty region":          func(s *Scope) { s.Region = "" },
		"wildcard region":       func(s *Scope) { s.Region = "*" },
		"empty account":         func(s *Scope) { s.AccountID = "" },
		"non-numeric account":   func(s *Scope) { s.AccountID = "12345678901*" },
		"empty partition":       func(s *Scope) { s.Partition = "" },
		"empty prefix":          func(s *Scope) { s.RepositoryPrefix = "" },
		"wildcard prefix":       func(s *Scope) { s.RepositoryPrefix = "loop-runtime-*" },
		"prefix with a slash":   func(s *Scope) { s.RepositoryPrefix = "loop-runtime-tenants/" },
		"prefix going upwards":  func(s *Scope) { s.RepositoryPrefix = "../x" },
		"uppercase in a prefix": func(s *Scope) { s.RepositoryPrefix = "Loop" },
	} {
		scope := stagingScope()
		mutate(&scope)
		if _, err := scope.SessionPolicy("tn-a"); !errors.Is(err, ErrInvalidScope) {
			t.Errorf("%s: error = %v, want ErrInvalidScope", name, err)
		}
	}
}

func TestScopeFromRoleARN_TakesPartitionAndAccountFromTheRole(t *testing.T) {
	scope, err := ScopeFromRoleARN("arn:aws:iam::123456789012:role/loop-runtime-prod-cell-0-registry-token", "us-east-1", "loop-runtime-tenants")
	if err != nil {
		t.Fatalf("ScopeFromRoleARN: %v", err)
	}
	want := Scope{Partition: "aws", Region: "us-east-1", AccountID: "123456789012", RepositoryPrefix: "loop-runtime-tenants"}
	if scope != want {
		t.Errorf("scope = %+v, want %+v", scope, want)
	}
	if _, err := ScopeFromRoleARN("not-an-arn", "us-east-1", "loop-runtime-tenants"); err == nil {
		t.Error("ScopeFromRoleARN accepted a malformed ARN")
	}
}
