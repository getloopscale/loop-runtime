// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The delete guard covers the resources that hold data. Deleting a CloudNativePG Cluster
// removes its instances and their volumes, and deleting its CRD collects every Cluster:
// for data there is no redeploy that brings the state back, only a restore.
//
// These read the rendered policy of the install that turns it on (values-mgmt.yaml) and
// evaluate its real matchConditions with cel-go, as the API server would.

type deleteGuard struct {
	Spec struct {
		MatchConstraints struct {
			ResourceRules []struct {
				APIGroups  []string `yaml:"apiGroups"`
				Operations []string `yaml:"operations"`
				Resources  []string `yaml:"resources"`
			} `yaml:"resourceRules"`
		} `yaml:"matchConstraints"`
		MatchConditions []struct {
			Name       string `yaml:"name"`
			Expression string `yaml:"expression"`
		} `yaml:"matchConditions"`
	} `yaml:"spec"`
}

func loadDeleteGuard(t *testing.T) deleteGuard {
	t.Helper()
	chart := publishedChart(t, "loop-runtime-admission-policies")
	rendered := renderChart(t, chart, "ap", nil, filepath.Join(chart, "values-mgmt.yaml"))
	for _, doc := range strings.Split(rendered, "\n---") {
		var head vapDoc
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
			continue
		}
		if head.Kind != "ValidatingAdmissionPolicy" || head.Metadata.Name != "loop-runtime-protect-platform-deletes" {
			continue
		}
		var guard deleteGuard
		if err := yaml.Unmarshal([]byte(doc), &guard); err != nil {
			t.Fatalf("decode the delete guard: %v", err)
		}
		return guard
	}
	t.Fatal("the chart renders no loop-runtime-protect-platform-deletes policy with values-mgmt.yaml")
	return deleteGuard{}
}

// guards reports whether a resource rule of the policy matches DELETE of group/resource.
func (g deleteGuard) guards(group, resource string) bool {
	for _, rule := range g.Spec.MatchConstraints.ResourceRules {
		if contains(rule.APIGroups, group) && contains(rule.Resources, resource) && contains(rule.Operations, "DELETE") {
			return true
		}
	}
	return false
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// applies reports whether every matchCondition holds for the request, which is when the
// API server runs the policy's validation (an unconditional refusal).
func (g deleteGuard) applies(t *testing.T, username, group, resource, name string) bool {
	t.Helper()
	vars := map[string]any{"request": map[string]any{
		"name":     name,
		"resource": map[string]any{"group": group, "resource": resource},
		"userInfo": map[string]any{"username": username, "groups": []any{"system:authenticated"}},
	}}
	for _, condition := range g.Spec.MatchConditions {
		if !evalCEL(t, condition.Expression, vars) {
			return false
		}
	}
	return true
}

const (
	someOperatorUser = "alice@example.com"
	cnpgOperator     = "system:serviceaccount:cnpg-system:cnpg-manager"
	barmanPlugin     = "system:serviceaccount:cnpg-system:plugin-barman-cloud"
)

func TestDeleteGuard_CoversTheResourcesThatHoldData(t *testing.T) {
	guard := loadDeleteGuard(t)
	for _, r := range []struct{ group, resource string }{
		{"postgresql.cnpg.io", "clusters"},
		{"postgresql.cnpg.io", "databases"},
		{"postgresql.cnpg.io", "poolers"},
		{"postgresql.cnpg.io", "backups"},
		{"postgresql.cnpg.io", "scheduledbackups"},
		{"barmancloud.cnpg.io", "objectstores"},
	} {
		if !guard.guards(r.group, r.resource) {
			t.Errorf("no rule matches DELETE of %s/%s", r.group, r.resource)
		}
		if !guard.applies(t, someOperatorUser, r.group, r.resource, "platform-postgres") {
			t.Errorf("a person deleting %s/%s is not refused", r.group, r.resource)
		}
	}
}

func TestDeleteGuard_CoversTheDefinitionsOfTheDataResources(t *testing.T) {
	guard := loadDeleteGuard(t)
	for _, crd := range []string{"clusters.postgresql.cnpg.io", "databases.postgresql.cnpg.io", "objectstores.barmancloud.cnpg.io"} {
		if !guard.applies(t, someOperatorUser, "apiextensions.k8s.io", "customresourcedefinitions", crd) {
			t.Errorf("a person deleting the CRD %s is not refused: its instances would be collected", crd)
		}
	}
	if guard.applies(t, someOperatorUser, "apiextensions.k8s.io", "customresourcedefinitions", "certificates.cert-manager.io") {
		t.Error("the guard reaches a CRD that is not the platform's")
	}
}

// The operator and its backup plugin remove their own objects, a Backup past the
// retention among them. Refusing them would stop retention, and while the binding only
// warns it would raise the alert on every expired backup.
func TestDeleteGuard_LeavesTheDataOperatorItsOwnResources(t *testing.T) {
	guard := loadDeleteGuard(t)
	for _, identity := range []string{cnpgOperator, barmanPlugin} {
		if guard.applies(t, identity, "postgresql.cnpg.io", "backups", "platform-postgres-20261130") {
			t.Errorf("%s is refused when it deletes a Backup", identity)
		}
		if guard.applies(t, identity, "barmancloud.cnpg.io", "objectstores", "platform-postgres") {
			t.Errorf("%s is refused on its own ObjectStore", identity)
		}
	}
}

// The exemption is for the data resources only: the operator's identity deleting what
// another controller owns is refused like anyone else.
func TestDeleteGuard_TheDataOperatorIsNotExemptElsewhere(t *testing.T) {
	guard := loadDeleteGuard(t)
	if !guard.applies(t, cnpgOperator, "argoproj.io", "applications", "tenant-a") {
		t.Error("the CloudNativePG operator may delete an Argo CD Application")
	}
	if !guard.applies(t, cnpgOperator, "apiextensions.k8s.io", "customresourcedefinitions", "clusters.postgresql.cnpg.io") {
		t.Error("the CloudNativePG operator may delete the Cluster CRD")
	}
}

func TestDeleteGuard_StillRefusesWhatItAlreadyGuarded(t *testing.T) {
	guard := loadDeleteGuard(t)
	if !guard.applies(t, someOperatorUser, "argoproj.io", "applications", "tenant-a") {
		t.Error("a person deleting an Argo CD Application is no longer refused")
	}
	if guard.applies(t, "system:serviceaccount:loop-runtime-system:loop-runtime-tenant-operator", "argoproj.io", "applications", "tenant-a") {
		t.Error("the tenant operator is refused on the Applications it owns")
	}
}
