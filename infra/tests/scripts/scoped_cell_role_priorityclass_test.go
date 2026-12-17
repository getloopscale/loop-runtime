// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scripts

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type scopedRule struct {
	APIGroups []string `json:"apiGroups"`
	Resources []string `json:"resources"`
	Verbs     []string `json:"verbs"`
}

// scopedCellRoleRules parses the ClusterRole scoped-kubeconfig.sh applies on a cell for
// the loop-runtime-ctrl-runtime identity the operators use through ClusterCredential.
func scopedCellRoleRules(t *testing.T) []scopedRule {
	t.Helper()
	raw, err := os.ReadFile("../../helmfile/scripts/lib/scoped-kubeconfig.sh")
	if err != nil {
		t.Fatalf("read scoped-kubeconfig.sh: %v", err)
	}
	m := regexp.MustCompile(`(?s)cat <<EOF \| kubectl apply -f - >/dev/null\n(apiVersion: rbac\.authorization\.k8s\.io/v1\nkind: ClusterRole\n.*?)\nEOF`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("scoped-kubeconfig.sh applies no ClusterRole heredoc")
	}
	var role struct {
		Rules []scopedRule `json:"rules"`
	}
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(string(m[1]), "${CLUSTER_ROLE}", "x")), &role); err != nil {
		t.Fatalf("parse the ClusterRole: %v", err)
	}
	return role.Rules
}

func grants(rules []scopedRule, group, resource, verb string) bool {
	for _, r := range rules {
		if (slices.Contains(r.APIGroups, group) || slices.Contains(r.APIGroups, "*")) &&
			(slices.Contains(r.Resources, resource) || slices.Contains(r.Resources, "*")) &&
			(slices.Contains(r.Verbs, verb) || slices.Contains(r.Verbs, "*")) {
			return true
		}
	}
	return false
}

// The cell's tenant-priority-classes release installs the tenant PriorityClasses, and the
// tenant reconcile reads the class of a tenant's plan through the scoped identity
// (operators/internal/tenant/tenant_priority.go, #682). The identity reads them and writes
// none: a second writer would fight the release over objects every tenant's pods name.
func TestTheScopedCellIdentityReadsPriorityClassesAndWritesNone(t *testing.T) {
	rules := scopedCellRoleRules(t)

	if !grants(rules, "scheduling.k8s.io", "priorityclasses", "get") {
		t.Error("the scoped cell ClusterRole does not grant get on scheduling.k8s.io/priorityclasses")
	}
	for _, verb := range []string{"create", "update", "patch", "delete"} {
		if grants(rules, "scheduling.k8s.io", "priorityclasses", verb) {
			t.Errorf("the scoped cell ClusterRole grants %s on scheduling.k8s.io/priorityclasses", verb)
		}
	}
}
