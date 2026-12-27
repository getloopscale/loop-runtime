// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryadmission_test

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// The restore fence of a cell (formal/delivery/RestoreCellFence.tla, #1309): spec.restoreGeneration
// of a release or a registration never goes down, and only the namespace controller deletes
// either of them.

const (
	// agentFieldOwner is the field manager of every write of the delivery agent
	// (deliveryagent.FieldOwner), the restore's fence included.
	agentFieldOwner         = "loop-runtime-delivery-agent"
	namespaceControllerUser = "system:serviceaccount:kube-system:namespace-controller"
	controllerManagerUser   = "system:kube-controller-manager"
	recordsDeletionPolicy   = "loop-runtime-delivery-records-deletion"
	registrationGenPolicy   = "loop-runtime-environment-registration-restore-generation"
	notBeingDeleted         = "in a namespace that is not being deleted"
)

// applyRelease is the agent's server-side apply of a release spec over the resourceVersion it
// read, as deliveryagent writes it. generation 0 leaves spec.restoreGeneration out, as an agent
// built before the field does.
func applyRelease(ctx context.Context, c client.Client, current *loopruntimev1.EnvironmentRelease, revision, generation int64) error {
	spec := map[string]any{
		"identity": map[string]any{
			"tenantID": current.Spec.Identity.TenantID, "projectID": current.Spec.Identity.ProjectID,
			"environmentUID": current.Spec.Identity.EnvironmentUID,
		},
		"epoch":    current.Spec.Epoch,
		"revision": revision,
		"snapshot": base64.StdEncoding.EncodeToString(current.Spec.Snapshot),
	}
	if generation != 0 {
		spec["restoreGeneration"] = generation
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": loopruntimev1.GroupVersion.String(),
		"kind":       "EnvironmentRelease",
		"metadata":   map[string]any{"name": current.Name, "namespace": current.Namespace, "resourceVersion": current.ResourceVersion},
		"spec":       spec,
	}}
	return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(agentFieldOwner), client.ForceOwnership)
}

func (c *cell) getRelease(t *testing.T, ns, name string) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	r := &loopruntimev1.EnvironmentRelease{}
	if err := c.admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, r); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestFencedReleaseRefusesAnOlderWrite: once the fence raised a release to generation 2, no
// write of generation 1 lands on it. An agent built before the field sends its apply under
// the same field manager without the field, and server-side apply then removes the field from
// the object: the refusal says the write takes the generation to an absent one. Were the field
// kept (another manager owning it), the older apply would pass, and this test would fail on
// the first expectation of each case.
func TestFencedReleaseRefusesAnOlderWrite(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	// The release is created by an agent built before the field, or by one that writes it.
	for _, created := range []struct {
		name       string
		generation int64
	}{{"created-without-generation", 0}, {"created-at-generation-1", 1}} {
		ns := c.namespace(t, created.name, tenantA, 1, loopruntimev1.NamespaceRoleApp)
		r := release(ns.Name, "release", tenantA, 1, 1)
		r.Spec.RestoreGeneration = created.generation
		if err := c.agent.Create(ctx, r, client.FieldOwner(agentFieldOwner)); err != nil {
			t.Fatalf("%s: agent creates the release: %v", created.name, err)
		}

		// The fence: the same spec, the generation raised, under the revision it has.
		expectAllowed(t, created.name+": the fence raises the generation under the same revision",
			applyRelease(ctx, c.agent, c.getRelease(t, ns.Name, "release"), 1, 2))
		if g := c.getRelease(t, ns.Name, "release").Spec.RestoreGeneration; g != 2 {
			t.Fatalf("%s: restoreGeneration after the fence is %d, want 2", created.name, g)
		}

		expectPolicy(t, created.name+": an older agent's apply, without the field, of a newer revision",
			applyRelease(ctx, c.agent, c.getRelease(t, ns.Name, "release"), 2, 0), releasePolicy, "from 2 to 1 (absent)")
		expectPolicy(t, created.name+": a command of generation 1 of a newer revision",
			applyRelease(ctx, c.agent, c.getRelease(t, ns.Name, "release"), 2, 1), releasePolicy, "from 2 to 1.")
		stale := c.getRelease(t, ns.Name, "release")
		stale.Spec.RestoreGeneration = 0
		stale.Spec.Revision = 2
		expectPolicy(t, created.name+": an UPDATE that leaves the field out",
			c.agent.Update(ctx, stale, client.FieldOwner(agentFieldOwner)), releasePolicy, "from 2 to 1 (absent)")
		late := release(ns.Name, "release", tenantA, 1, 3)
		if err := c.agent.Create(ctx, late, client.FieldOwner(agentFieldOwner)); !apierrors.IsAlreadyExists(err) {
			t.Errorf("%s: an older agent's CREATE over the fenced release: %v, want AlreadyExists", created.name, err)
		}
		if got := c.getRelease(t, ns.Name, "release"); got.Spec.RestoreGeneration != 2 || got.Spec.Revision != 1 {
			t.Fatalf("%s: after the refused writes the release holds generation %d revision %d, want 2 and 1",
				created.name, got.Spec.RestoreGeneration, got.Spec.Revision)
		}

		// The restored database's commands carry generation 2, and the fence repeated is the
		// same write again.
		expectAllowed(t, created.name+": the fence again",
			applyRelease(ctx, c.agent, c.getRelease(t, ns.Name, "release"), 1, 2))
		expectAllowed(t, created.name+": a command of generation 2",
			applyRelease(ctx, c.agent, c.getRelease(t, ns.Name, "release"), 2, 2))
		// The operator's metadata writes keep the spec, and the generation with it.
		withFinalizer := c.getRelease(t, ns.Name, "release")
		withFinalizer.Finalizers = []string{finalizer}
		expectAllowed(t, created.name+": the operator adds its finalizer", c.operator.Update(ctx, withFinalizer))
		lowered := c.getRelease(t, ns.Name, "release")
		lowered.Spec.RestoreGeneration = 1
		expectPolicy(t, created.name+": the operator lowers the generation", c.operator.Update(ctx, lowered), releasePolicy, "from 2 to 1.")
		if got := c.getRelease(t, ns.Name, "release"); got.Spec.RestoreGeneration != 2 || got.Spec.Revision != 2 {
			t.Fatalf("%s: the release ends at generation %d revision %d, want 2 and 2",
				created.name, got.Spec.RestoreGeneration, got.Spec.Revision)
		}
	}
}

// TestFencedRegistrationRefusesAnOlderWrite: the registration's restoreGeneration never goes
// down either, so a tombstone sent before the restore cannot land after the fence.
func TestFencedRegistrationRefusesAnOlderWrite(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "fenced-registration", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "fenced-registration", Namespace: platformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{Identity: tenantA, CellID: "cell-0", Epoch: 1,
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}},
			ExecutionProfile: testProfile, Limits: testLimits, References: testReferences},
	}
	mustCreate(t, c.registry, reg)
	get := func() *loopruntimev1.EnvironmentRegistration {
		r := &loopruntimev1.EnvironmentRegistration{}
		if err := c.admin.Get(ctx, client.ObjectKeyFromObject(reg), r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	awaitPolicy := func(what string, probe func() error, detail string) {
		t.Helper()
		c.awaitRefusal(t, what, probe, registrationGenPolicy, detail)
	}

	r := get()
	r.Spec.RestoreGeneration = 2
	expectAllowed(t, "the fence raises the registration's generation", c.registry.Update(ctx, r))
	awaitPolicy("the registration policy", func() error {
		r := get()
		r.Spec.RestoreGeneration = 1
		return c.registry.Update(ctx, r, client.DryRunAll)
	}, "from 2 to 1.")
	r = get()
	r.Spec.RestoreGeneration = 0
	r.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	expectPolicy(t, "a tombstone without the field", c.registry.Update(ctx, r), registrationGenPolicy, "from 2 to 1 (absent)")
	r = get()
	r.Spec.RestoreGeneration = 1
	r.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	expectPolicy(t, "a tombstone of generation 1", c.registry.Update(ctx, r), registrationGenPolicy, "from 2 to 1.")
	if got := get(); got.Spec.Tombstone != nil || got.Spec.RestoreGeneration != 2 {
		t.Fatalf("after the refused tombstones the registration holds tombstone %v at generation %d", got.Spec.Tombstone, got.Spec.RestoreGeneration)
	}
	r = get()
	r.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	expectAllowed(t, "a tombstone of generation 2", c.registry.Update(ctx, r))
	expectPolicy(t, "the registry writer deletes the registration", c.registry.Delete(ctx, get()), recordsDeletionPolicy, "Only the namespace controller")
}

// TestOnlyTheNamespaceControllerDeletesAReleaseOfANamespaceGoingAway: no identity of the cell
// deletes a release, the administrator included, and the namespace controller only once the
// namespace is being deleted.
func TestOnlyTheNamespaceControllerDeletesAReleaseOfANamespaceGoingAway(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	ns := c.namespace(t, "release-deletion", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	expectAllowed(t, "agent creates a release", c.agent.Create(ctx, release(ns.Name, "release", tenantA, 1, 1)))
	r := func() *loopruntimev1.EnvironmentRelease { return release(ns.Name, "release", tenantA, 1, 1) }

	expectRBAC(t, "agent deletes the release", c.agent.Delete(ctx, r()))
	expectRBAC(t, "operator deletes the release", c.operator.Delete(ctx, r()))
	c.awaitRefusal(t, "the deletion policy", func() error { return c.admin.Delete(ctx, r(), client.DryRunAll) },
		recordsDeletionPolicy, "Only the namespace controller deletes this EnvironmentRelease")
	expectPolicy(t, "admin deletes the release", c.admin.Delete(ctx, r()), recordsDeletionPolicy, "Only the namespace controller")
	kcm := c.controllerManager(t)
	expectPolicy(t, "the namespace controller deletes the release of a live namespace",
		c.as(namespaceControllerUser).Delete(ctx, r(), client.DryRunAll), recordsDeletionPolicy, notBeingDeleted)
	expectPolicy(t, "kube-controller-manager deletes the release of a live namespace",
		kcm.Delete(ctx, r(), client.DryRunAll), recordsDeletionPolicy, notBeingDeleted)

	if err := c.admin.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	c.awaitNamespaceDeletionSeen(t, ns.Name, "release")
	expectAllowed(t, "kube-controller-manager deletes the release of a namespace going away",
		kcm.Delete(ctx, r(), client.DryRunAll))
	expectAllowed(t, "the namespace controller deletes the release of a namespace going away",
		c.as(namespaceControllerUser).Delete(ctx, r()))
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(r()), &loopruntimev1.EnvironmentRelease{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the release after the namespace controller deleted it: %v, want not found", err)
	}

	// A release stored under the name of a namespace that is gone: the API server answers that
	// the namespace is not found before any policy decides (Kubernetes 1.34). Such a release is
	// removed through a namespace created again for cleanup (#1202), whose deletion lets the
	// namespace controller delete it
	// (TestNamespaceControllerDeletesALateReleaseInANamespaceMarkedForCleanup).
	gone := c.namespace(t, "release-deletion-gone", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	expectAllowed(t, "agent creates a release", c.agent.Create(ctx, release(gone.Name, "release", tenantA, 1, 1)))
	c.leaveUnderName(t, gone, true)
	err := c.as(namespaceControllerUser).Delete(ctx, release(gone.Name, "release", tenantA, 1, 1), client.DryRunAll)
	if !apierrors.IsNotFound(err) || !strings.Contains(err.Error(), `namespace "release-deletion-gone" not found`) {
		t.Errorf("the namespace controller deletes a release under a gone namespace: %s, want the namespace not found", classify(err))
	}
}

// awaitNamespaceDeletionSeen blocks until the deletion policy sees the namespace being
// deleted: a dry-run DELETE of the named release by the namespace controller is no longer
// refused for a namespace that is not being deleted. The policy reads namespaceObject from
// the API server's informer, which sees the deletion a moment after it is written.
func (c *cell) awaitNamespaceDeletionSeen(t *testing.T, ns, name string) {
	t.Helper()
	nc := c.as(namespaceControllerUser)
	deadline := time.Now().Add(propagationDeadline)
	for {
		v := classify(nc.Delete(context.Background(), &loopruntimev1.EnvironmentRelease{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}, client.DryRunAll))
		if v.policy != recordsDeletionPolicy || !strings.Contains(v.detail, notBeingDeleted) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the deletion policy did not see namespace %s being deleted within %s; last answer: %s", ns, propagationDeadline, v)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// emptyReleasesAsNamespaceController deletes every release of a namespace being deleted, as
// the namespace controller does.
func (c *cell) emptyReleasesAsNamespaceController(t *testing.T, ns string) {
	t.Helper()
	ctx := context.Background()
	var list loopruntimev1.EnvironmentReleaseList
	if err := c.admin.List(ctx, &list, client.InNamespace(ns)); err != nil {
		t.Fatalf("list the releases of namespace %s: %v", ns, err)
	}
	for i := range list.Items {
		c.awaitNamespaceDeletionSeen(t, ns, list.Items[i].Name)
		if err := c.as(namespaceControllerUser).Delete(ctx, &list.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("the namespace controller deletes release %s/%s: %v", ns, list.Items[i].Name, err)
		}
	}
}

// controllerManager is a client of the kube-controller-manager user, with the namespace
// controller's ClusterRole, as a cluster that runs its controllers without
// --use-service-account-credentials grants it.
func (c *cell) controllerManager(t *testing.T) client.Client {
	t.Helper()
	mustCreate(t, c.admin, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "test-kube-controller-manager-namespace-controller"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "system:controller:namespace-controller"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: controllerManagerUser}},
	})
	cfg := rest.CopyConfig(c.cell.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: controllerManagerUser, Groups: []string{"system:authenticated"}}
	kcm, err := client.New(cfg, client.Options{Scheme: c.cell.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	return kcm
}
