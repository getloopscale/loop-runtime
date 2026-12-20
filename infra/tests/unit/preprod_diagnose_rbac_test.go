// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	yamlv3 "gopkg.in/yaml.v3"
)

// diagnoseRBAC reads the objects of infra/preprod/<file>, one per YAML document.
func diagnoseRBAC(t *testing.T, file string) (roles []rbacv1.PolicyRule, bindings []rbacv1.Subject, roleRefs []string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "preprod", file))
	if err != nil {
		t.Fatal(err)
	}
	dec := yamlv3.NewDecoder(bytes.NewReader(body))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		raw, err := yamlv3.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		switch doc["kind"] {
		case "ClusterRole", "Role":
			var role rbacv1.ClusterRole
			if err := yaml.Unmarshal(raw, &role); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			roles = append(roles, role.Rules...)
		case "ClusterRoleBinding", "RoleBinding":
			var binding rbacv1.RoleBinding
			if err := yaml.Unmarshal(raw, &binding); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			bindings = append(bindings, binding.Subjects...)
			roleRefs = append(roleRefs, binding.RoleRef.Kind+"/"+binding.RoleRef.Name)
		default:
			t.Fatalf("%s holds a %v, which is no RBAC object of the diagnosis", file, doc["kind"])
		}
	}
	return roles, bindings, roleRefs
}

// The diagnose action reads; it never writes, never reads a Secret, never runs anything in a pod
// and never reads a log or opens a port-forward.
func TestTheDiagnoseIdentityOnlyReads(t *testing.T) {
	forbidden := []string{"secrets", "pods/exec", "pods/attach", "pods/portforward", "pods/log", "pods/proxy", "nodes/proxy", "configmaps", "serviceaccounts/token", "*"}
	for _, file := range []string{"diagnose-rbac.yaml", "diagnose-rbac-core.yaml"} {
		rules, subjects, refs := diagnoseRBAC(t, file)
		if len(rules) == 0 {
			t.Fatalf("%s grants nothing", file)
		}
		for _, rule := range rules {
			for _, verb := range rule.Verbs {
				if !slices.Contains([]string{"get", "list", "watch"}, verb) {
					t.Errorf("%s grants %q on %v: the diagnosis only reads", file, verb, rule.Resources)
				}
			}
			for _, resource := range rule.Resources {
				if slices.Contains(forbidden, resource) {
					t.Errorf("%s grants %v on %s", file, rule.Verbs, resource)
				}
			}
			if slices.Contains(rule.APIGroups, "*") || len(rule.NonResourceURLs) > 0 {
				t.Errorf("%s has a rule wider than named resources: %+v", file, rule)
			}
		}
		for _, subject := range subjects {
			if subject.Kind != "Group" || subject.Name != "loopscale:diagnose" {
				t.Errorf("%s binds %s %s; only the group loopscale:diagnose", file, subject.Kind, subject.Name)
			}
		}
		for _, ref := range refs {
			if ref != "ClusterRole/loopscale-diagnose" && ref != "Role/loopscale-diagnose-metrics-query" {
				t.Errorf("%s binds the group to %s", file, ref)
			}
		}
	}
}

// The service proxy is the one way to the metrics store's query API, and it reaches every port
// of every Service it is not pinned to.
func TestTheDiagnoseIdentityReachesOnlyTheMetricsStoreQueryPort(t *testing.T) {
	for _, file := range []string{"diagnose-rbac.yaml", "diagnose-rbac-core.yaml"} {
		rules, _, _ := diagnoseRBAC(t, file)
		for _, rule := range rules {
			if !slices.Contains(rule.Resources, "services/proxy") {
				continue
			}
			if len(rule.Resources) != 1 || !slices.Equal(rule.ResourceNames, []string{"metrics-store:9090"}) || !slices.Equal(rule.Verbs, []string{"get"}) {
				t.Errorf("%s: services/proxy must be get on metrics-store:9090 alone, got %+v", file, rule)
			}
		}
	}
}

// Placement is read from the Tenant objects on core: spec.cellID names the cell each tenant's
// apps run on. A capacity run put every app on cell-0 and none on cell-1, and the diagnosis has
// to show which cell each tenant was given.
func TestTheDiagnoseIdentityReadsWhichCellEachTenantIsOn(t *testing.T) {
	rules, _, _ := diagnoseRBAC(t, "diagnose-rbac.yaml")
	for _, rule := range rules {
		if slices.Contains(rule.APIGroups, "runtime.getloopscale.com") && slices.Contains(rule.Resources, "tenants") &&
			slices.Contains(rule.Verbs, "list") && slices.Contains(rule.Verbs, "get") {
			return
		}
	}
	t.Error("diagnose-rbac.yaml grants no get and list on tenants.runtime.getloopscale.com")
}
