// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// The NetworkPolicies the operator writes in a tenant or preview namespace stay as the
// platform wrote them: a tenant identity can neither change nor delete them. These read the
// policy the cells install (the chart's base values) and evaluate its real CEL with cel-go,
// as the API server would.

const (
	npGuardPolicy  = "loop-runtime-protect-platform-networkpolicies"
	npGuardBinding = "loop-runtime-protect-platform-networkpolicies-binding"
	managedByLabel = "runtime.getloopscale.com/managed-by"
	// A ServiceAccount of the tenant's own namespace, as the deployer is.
	tenantIdentity = "system:serviceaccount:loop-runtime-tn-0123456789abcdef-app-production:loop-runtime-deployer"
	// The identity the operator writes the cells with (infra/helmfile/scripts/lib/scoped-kubeconfig.sh).
	cellOperatorIdentity = "system:serviceaccount:loop-runtime-system:loop-runtime-ctrl-runtime"
)

type npGuard struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		MatchConstraints struct {
			ResourceRules []struct {
				Operations []string `yaml:"operations"`
				Resources  []string `yaml:"resources"`
			} `yaml:"resourceRules"`
			NamespaceSelector nsSelector `yaml:"namespaceSelector"`
		} `yaml:"matchConstraints"`
		MatchResources struct {
			NamespaceSelector nsSelector `yaml:"namespaceSelector"`
		} `yaml:"matchResources"`
		MatchConditions []struct {
			Name       string `yaml:"name"`
			Expression string `yaml:"expression"`
		} `yaml:"matchConditions"`
		Validations []struct {
			Expression string `yaml:"expression"`
		} `yaml:"validations"`
	} `yaml:"spec"`
}

// nsSelector is metav1.LabelSelector with the YAML names of the rendered manifest.
type nsSelector struct {
	MatchLabels      map[string]string `yaml:"matchLabels"`
	MatchExpressions []struct {
		Key      string   `yaml:"key"`
		Operator string   `yaml:"operator"`
		Values   []string `yaml:"values"`
	} `yaml:"matchExpressions"`
}

func (n nsSelector) labelSelector() *metav1.LabelSelector {
	sel := &metav1.LabelSelector{MatchLabels: n.MatchLabels}
	for _, e := range n.MatchExpressions {
		sel.MatchExpressions = append(sel.MatchExpressions, metav1.LabelSelectorRequirement{
			Key: e.Key, Operator: metav1.LabelSelectorOperator(e.Operator), Values: e.Values,
		})
	}
	return sel
}

// loadNPGuard returns the policy and its binding as the cells install them.
func loadNPGuard(t *testing.T) (policy, binding npGuard) {
	t.Helper()
	chart := publishedChart(t, "loop-runtime-admission-policies")
	rendered := renderChart(t, chart, "ap", nil)
	for _, doc := range strings.Split(rendered, "\n---") {
		var d npGuard
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			continue
		}
		switch {
		case d.Kind == "ValidatingAdmissionPolicy" && d.Metadata.Name == npGuardPolicy:
			policy = d
		case d.Kind == "ValidatingAdmissionPolicyBinding" && d.Metadata.Name == npGuardBinding:
			binding = d
		}
	}
	if policy.Kind == "" || binding.Kind == "" {
		t.Fatalf("the chart renders no %s policy and binding with its base values", npGuardPolicy)
	}
	return policy, binding
}

// admits reports whether the policy lets user do operation on a NetworkPolicy whose stored
// labels are stored. It is false only when every matchCondition matches and a validation fails.
func (g npGuard) admits(t *testing.T, user, operation string, stored map[string]any) bool {
	t.Helper()
	request := map[string]any{
		"operation": operation,
		"userInfo":  map[string]any{"username": user, "groups": []any{"system:serviceaccounts", "system:authenticated"}},
	}
	oldObject := map[string]any{"metadata": map[string]any{"name": "deny-all"}}
	if stored != nil {
		oldObject["metadata"].(map[string]any)["labels"] = stored
	}
	vars := map[string]any{"request": request, "oldObject": oldObject, "object": nil}
	if operation == "UPDATE" {
		// The change a tenant would make: the policy no longer selects any pod.
		vars["object"] = map[string]any{
			"metadata": map[string]any{"name": "deny-all"},
			"spec":     map[string]any{"podSelector": map[string]any{"matchLabels": map[string]any{"none": "none"}}},
		}
	}
	for _, mc := range g.Spec.MatchConditions {
		if !evalCEL(t, mc.Expression, vars) {
			return true
		}
	}
	for _, v := range g.Spec.Validations {
		if !evalCEL(t, v.Expression, vars) {
			return false
		}
	}
	return true
}

func platformLabels(controller string) map[string]any {
	return map[string]any{managedByLabel: controller}
}

func TestPlatformNetworkPolicyGuardMatchesUpdateAndDelete(t *testing.T) {
	policy, _ := loadNPGuard(t)
	var ops []string
	for _, rule := range policy.Spec.MatchConstraints.ResourceRules {
		if slices.Contains(rule.Resources, "networkpolicies") {
			ops = append(ops, rule.Operations...)
		}
	}
	for _, op := range []string{"UPDATE", "DELETE"} {
		if !slices.Contains(ops, op) {
			t.Errorf("the policy does not match %s of a NetworkPolicy (operations %v)", op, ops)
		}
	}
}

func TestPlatformNetworkPolicyGuardCoversTenantAndPreviewNamespaces(t *testing.T) {
	policy, binding := loadNPGuard(t)
	for _, controller := range []string{"environment-controller", "preview-controller"} {
		ns := labels.Set{managedByLabel: controller}
		for name, sel := range map[string]nsSelector{
			"policy":  policy.Spec.MatchConstraints.NamespaceSelector,
			"binding": binding.Spec.MatchResources.NamespaceSelector,
		} {
			if len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0 {
				t.Fatalf("the %s has no namespaceSelector", name)
			}
			s, err := metav1.LabelSelectorAsSelector(sel.labelSelector())
			if err != nil {
				t.Fatalf("%s namespaceSelector: %v", name, err)
			}
			if !s.Matches(ns) {
				t.Errorf("the %s does not select a namespace managed by %s", name, controller)
			}
		}
	}
}

func TestPlatformNetworkPolicyGuardRefusesATenantChangeOrDelete(t *testing.T) {
	policy, _ := loadNPGuard(t)
	for _, controller := range []string{"environment-controller", "preview-controller"} {
		for _, op := range []string{"UPDATE", "DELETE"} {
			if policy.admits(t, tenantIdentity, op, platformLabels(controller)) {
				t.Errorf("a tenant identity may %s a NetworkPolicy managed by %s", op, controller)
			}
		}
	}
}

func TestPlatformNetworkPolicyGuardLeavesTheTenantsOwnPolicies(t *testing.T) {
	policy, _ := loadNPGuard(t)
	for _, op := range []string{"UPDATE", "DELETE"} {
		if !policy.admits(t, tenantIdentity, op, nil) {
			t.Errorf("a tenant identity may not %s a NetworkPolicy of its own", op)
		}
		if !policy.admits(t, tenantIdentity, op, map[string]any{"app": "web"}) {
			t.Errorf("a tenant identity may not %s a labelled NetworkPolicy of its own", op)
		}
	}
}

// The operator writes the cells as loop-runtime-ctrl-runtime: it must keep correcting the
// policies it owns.
func TestPlatformNetworkPolicyGuardLetsTheOperatorKeepItsPolicies(t *testing.T) {
	policy, _ := loadNPGuard(t)
	for _, op := range []string{"UPDATE", "DELETE"} {
		if !policy.admits(t, cellOperatorIdentity, op, platformLabels("environment-controller")) {
			t.Errorf("the operator's cell identity may not %s the policies it owns", op)
		}
	}
}
