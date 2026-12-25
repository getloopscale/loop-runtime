// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
)

const ownershipRootsPolicy = "loop-runtime-ownership-roots"

func ownershipRoot(ns, name string, id loopruntimev1.EnvironmentIdentity) *loopruntimev1.OwnershipRoot {
	return &loopruntimev1.OwnershipRoot{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
			"runtime.getloopscale.com/tenant-uid":      id.TenantUID,
			"runtime.getloopscale.com/project-uid":     id.ProjectUID,
			"runtime.getloopscale.com/environment-uid": id.EnvironmentUID,
		}},
		Spec: loopruntimev1.OwnershipRootSpec{
			ReleaseUID: "0d000000-0000-4000-8000-000000000001", Component: "shop-api",
			Unit: loopruntimev1.OwnershipUnitWorkload, Revision: 1,
			Content: "6b86b273ff34fce19d6b804eff5a3f5747ada4eaa22f1d49c01e52ddb7875b4b",
		},
	}
}

// Only the cell operator creates, changes or deletes an ownership root: RBAC grants it to no
// other identity of the cell, and the policy refuses it to anyone else who holds the right
// (an administrator included). Its spec never changes, and it carries the environment's
// labels like every other operator write.
func TestOwnershipRootsAreTheCellOperatorsAlone(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "shop-roots-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	c.awaitRefusal(t, "the ownership roots policy", func() error {
		return c.admin.Create(ctx, ownershipRoot(ns.Name, "probe", tenantA), client.DryRunAll)
	}, ownershipRootsPolicy, "Only the cell operator writes an ownership root")

	expectAllowed(t, "operator creates a root", c.operator.Create(ctx, ownershipRoot(ns.Name, "r1", tenantA)))
	get := func() *loopruntimev1.OwnershipRoot {
		r := &loopruntimev1.OwnershipRoot{}
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "r1"}, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := get()
	r.Spec.Revision = 2
	expectStructural(t, "operator changes a root's spec", c.operator.Update(ctx, r), "spec")
	r = get()
	r.Annotations = map[string]string{"note": "kept"}
	expectAllowed(t, "operator updates a root's metadata", c.operator.Update(ctx, r))
	expectPolicy(t, "operator creates a root without the environment's labels", c.operator.Create(ctx, func() *loopruntimev1.OwnershipRoot {
		u := ownershipRoot(ns.Name, "unlabelled", tenantA)
		u.Labels = nil
		return u
	}()), writesPolicy, "not labelled with the tenant, project and environment UIDs")

	tenantWorkload := c.as("system:serviceaccount:" + ns.Name + ":default")
	for _, who := range []struct {
		name string
		c    client.Client
	}{{"delivery agent", c.agent}, {"tenant controller", c.registry}, {"tenant workload", tenantWorkload}} {
		expectRBAC(t, who.name+" creates a root", who.c.Create(ctx, ownershipRoot(ns.Name, "foreign", tenantA)))
		expectRBAC(t, who.name+" deletes a root", who.c.Delete(ctx, get()))
	}
	expectPolicy(t, "administrator creates a root", c.admin.Create(ctx, ownershipRoot(ns.Name, "admin-made", tenantA)),
		ownershipRootsPolicy, "Only the cell operator writes an ownership root")
	expectPolicy(t, "administrator deletes the operator's root", c.admin.Delete(ctx, get()),
		ownershipRootsPolicy, "Only the cell operator writes an ownership root")
	expectAllowed(t, "operator deletes its root", c.operator.Delete(ctx, get()))

	// An object whose owner reference to a root blocks the root's deletion needs update on the
	// root's finalizers where OwnerReferencesPermissionEnforcement is on (envtest leaves it
	// off, so the grant is checked by review): the operator holds it, no one else does.
	for user, want := range map[string]bool{celltest.ServiceAccount(operatorSA): true, celltest.ServiceAccount(agentSA): false,
		celltest.ServiceAccount(registrySA): false, "system:serviceaccount:" + ns.Name + ":default": false} {
		review, err := c.clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
			Spec: authorizationv1.SubjectAccessReviewSpec{User: user, Groups: []string{"system:serviceaccounts", "system:authenticated"},
				ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: ns.Name, Verb: "update",
					Group: "runtime.getloopscale.com", Resource: "ownershiproots", Subresource: "finalizers"}}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if review.Status.Allowed != want {
			t.Errorf("%s may update the finalizers of a root: %v, want %v", user, review.Status.Allowed, want)
		}
	}
}

// A service account of kube-system is let through the ownership roots policy only to change
// or delete a root: the garbage collector writes a root's finalizers and the namespace
// controller deletes it with its namespace. It never creates one, even with every right RBAC
// can grant, so a root that exists was created by the cell operator, and the release effects
// may adopt one whose spec is the revision's (releaseapply.Applier).
func TestKubeSystemNeverCreatesAnOwnershipRoot(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	const addon = "system:serviceaccount:kube-system:cluster-admin-addon"
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system-addon-cluster-admin"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "cluster-admin-addon", Namespace: "kube-system"}},
	}
	if err := c.admin.Create(ctx, binding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.admin.Delete(context.Background(), binding) })
	ns := c.namespace(t, "shop-roots-ks", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	kubeSystem := c.as(addon)
	expectPolicy(t, "a kube-system service account with cluster-admin creates a root",
		kubeSystem.Create(ctx, ownershipRoot(ns.Name, "kube-system-made", tenantA)),
		ownershipRootsPolicy, "Only the cell operator writes an ownership root")
	expectAllowed(t, "operator creates a root", c.operator.Create(ctx, ownershipRoot(ns.Name, "r1", tenantA)))
	r := &loopruntimev1.OwnershipRoot{}
	if err := c.admin.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: "r1"}, r); err != nil {
		t.Fatal(err)
	}
	r.Finalizers = append(r.Finalizers, "foregroundDeletion")
	expectAllowed(t, "a kube-system service account writes a root's finalizers", kubeSystem.Update(ctx, r))
}
