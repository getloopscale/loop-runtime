// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/typematrix"
)

// operatorRoleName is the ClusterRole the cell operator writes a release's objects with.
const operatorRoleName = "loop-runtime-delivery-operator"

// allVerbs are the verbs a rule of the operator's role can grant on a resource of the matrix.
var allVerbs = []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}

// The cell operator's ClusterRole grants on the resources of the type matrix exactly what the
// matrix derives from the contracts (typematrix.Matrix.OperatorAccess): every verb a contract
// needs, and no verb, no resource name and no wildcard a contract does not. A grant that comes
// from anywhere but the matrix fails here, in both directions.
func TestOperatorRoleIsTheTypeMatrix(t *testing.T) {
	m, err := typematrix.Read()
	if err != nil {
		t.Fatal(err)
	}
	role := operatorRole(t)
	granted := map[string][]string{}
	for i, rule := range role.Rules {
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				if group == "*" || resource == "*" || slices.Contains(rule.Verbs, "*") {
					t.Errorf("rule %d of %s grants a wildcard (%v %v %v): the matrix grants by resource and verb", i, operatorRoleName, rule.APIGroups, rule.Resources, rule.Verbs)
					continue
				}
				if !m.Registers(group, resource) {
					continue
				}
				if len(rule.ResourceNames) > 0 {
					t.Errorf("rule %d of %s grants %s by name %v: the matrix grants a resource of it whole", i, operatorRoleName, groupResource(group, resource), rule.ResourceNames)
				}
				key := groupResource(group, resource)
				granted[key] = append(granted[key], rule.Verbs...)
			}
		}
	}
	want := map[string][]string{}
	for _, a := range m.OperatorAccess {
		want[groupResource(a.Group, a.Resource)] = a.Verbs
	}
	for key, verbs := range granted {
		have := sortedVerbs(verbs)
		if !slices.Equal(have, sortedVerbs(want[key])) {
			t.Errorf("%s grants %v on %s; the type matrix derives %v", operatorRoleName, have, key, want[key])
		}
	}
	for key, verbs := range want {
		if _, ok := granted[key]; !ok {
			t.Errorf("%s grants nothing on %s; the type matrix derives %v", operatorRoleName, key, verbs)
		}
	}
}

// Through the API server's own authorizer, the operator's service account may do on each
// resource of the type matrix exactly what the matrix derives, in a namespace of an
// environment: it writes an object of each kind it renders or creates, and it can neither
// read nor write one a platform controller writes.
func TestOperatorMayWriteWhatItRendersAndNothingAPlatformControllerWrites(t *testing.T) {
	m, err := typematrix.Read()
	if err != nil {
		t.Fatal(err)
	}
	c := startCell(t)
	ctx := context.Background()
	ns := "role-matrix"
	c.namespace(t, ns, tenantA, 1, loopruntimev1.NamespaceRoleApp)
	operator := celltest.ServiceAccount(operatorSA)

	derived := map[string][]string{}
	for _, a := range m.OperatorAccess {
		derived[groupResource(a.Group, a.Resource)] = a.Verbs
	}
	for _, k := range m.Kinds {
		want := derived[groupResource(k.Group, k.Resource)]
		for _, verb := range allVerbs {
			review, err := c.clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					User:               operator,
					Groups:             []string{"system:serviceaccounts", "system:serviceaccounts:" + platformNamespace, "system:authenticated"},
					ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: ns, Verb: verb, Group: k.Group, Resource: k.Resource},
				},
			}, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if allowed := slices.Contains(want, verb); review.Status.Allowed != allowed {
				t.Errorf("the operator may %s %s: %v, want %v (type matrix: %v)", verb, groupResource(k.Group, k.Resource), review.Status.Allowed, allowed, want)
			}
		}
	}

	// A write past the authorizer: what the admission policies or the schema make of the
	// empty probe object does not matter here, only that RBAC let it through or refused it.
	served := map[string]bool{}
	resources, err := c.clientset.Discovery().ServerPreferredNamespacedResources()
	if err != nil {
		t.Fatal(err)
	}
	for _, list := range resources {
		for _, r := range list.APIResources {
			gv := strings.SplitN(list.GroupVersion, "/", 2)
			group := ""
			if len(gv) == 2 {
				group = gv[0]
			}
			served[groupResource(group, r.Name)] = true
		}
	}
	probed := map[typematrix.Origin]int{}
	for _, contract := range m.Contracts {
		k, _ := m.Kind(contract.Group, contract.Kind)
		key := groupResource(k.Group, k.Resource)
		if !served[key] {
			continue
		}
		creates := slices.Contains(derived[key], "create")
		switch contract.Origin {
		case typematrix.OriginRenderer, typematrix.OriginOperator:
			if !creates {
				t.Errorf("%s from %s is written by the operator, and the type matrix derives no create on it", key, contract.Producer)
			}
		case typematrix.OriginPlatformController:
			if creates {
				t.Errorf("%s from %s is written by a platform controller, and the type matrix derives create on it", key, contract.Producer)
			}
		default:
			continue
		}
		probed[contract.Origin]++
		probe := &unstructured.Unstructured{}
		probe.SetAPIVersion(apiVersion(k))
		probe.SetKind(k.Kind)
		probe.SetNamespace(ns)
		probe.SetName("role-probe")
		err := c.operator.Create(ctx, probe, client.DryRunAll)
		if refused := classify(err).cause == "rbac"; refused == creates {
			t.Errorf("the operator creates %s (%s from %s): %s; the type matrix derives create %v", key, contract.Kind, contract.Producer, classify(err), creates)
		}
	}
	if probed[typematrix.OriginRenderer] == 0 || probed[typematrix.OriginPlatformController] == 0 {
		t.Fatalf("wrote %v; want at least one rendered kind and one of a platform controller served by this cell", probed)
	}
}

// operatorRole is the operator's ClusterRole as the admission-policies chart renders it.
func operatorRole(t *testing.T) *rbacv1.ClusterRole {
	t.Helper()
	for _, obj := range celltest.DeliveryContract(t) {
		if obj.GetKind() != "ClusterRole" || obj.GetName() != operatorRoleName {
			continue
		}
		var role rbacv1.ClusterRole
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &role); err != nil {
			t.Fatal(err)
		}
		return &role
	}
	t.Fatalf("the delivery contract renders no ClusterRole %s", operatorRoleName)
	return nil
}

func groupResource(group, resource string) string {
	if group == "" {
		return resource
	}
	return resource + "." + group
}

func apiVersion(k typematrix.Kind) string {
	if k.Group == "" {
		return k.Version
	}
	return fmt.Sprintf("%s/%s", k.Group, k.Version)
}

// sortedVerbs is verbs without repeats, in the order of allVerbs.
func sortedVerbs(verbs []string) []string {
	var out []string
	for _, v := range allVerbs {
		if slices.Contains(verbs, v) {
			out = append(out, v)
		}
	}
	return out
}
