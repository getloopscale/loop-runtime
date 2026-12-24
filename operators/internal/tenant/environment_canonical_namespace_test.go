// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Ginkgo envtest specs that pin the EnvironmentController's canonical
// namespace contract (plan 2026-06-09-m2-operator-canonical-fix v1.4, T3.1):
//
//   - An Environment CR with Project=sample and Environment=production makes
//     the controller create the namespace pkg/naming.Namespace composes, never
//     the two-segment legacy form.
//   - An Environment CR whose tenant leaves no room for the namespace's hash
//     gets NamespaceReady=False Reason=NameTooLong and is not requeued (which
//     would hammer the API server with invalid Creates). The project and
//     environment text is cut to fit (#1387), so only the tenant can overflow.
//
// Each spec creates an Environment CR, waits for the reconcile to settle,
// then asserts on the created Namespace or the status condition.
//
// These specs exercise the Environment controller but live in this package
// because the envtest suite that runs both the Tenant and the Environment
// controllers (the Environment needs its parent Tenant) is this one; the
// environment package has only fake-client tests and no envtest suite.

package tenant_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// overflowTenant is a tenant id too long to leave room for the namespace's hash.
const overflowTenant = "tn-very-long-tenant-name-that-leaves-no-room"

// canonicalNamespaceEnvironment constructs an Environment CR in the `default`
// namespace with the (project, env, tenant) tuple under test.
func canonicalNamespaceEnvironment(project, envName, tenantName string) *loopruntimev1.Environment {
	return &loopruntimev1.Environment{
		ObjectMeta: metav1.ObjectMeta{
			// #273: the Environment CR identity includes the project.
			Name:      composedName(naming.EnvironmentCRName(tenantName, project, envName)),
			Namespace: "default",
		},
		Spec: loopruntimev1.EnvironmentCRSpec{
			TenantRef:   loopruntimev1.TenantRef{Name: tenantName},
			Environment: envName,
			Project:     project,
			// Spec.Namespace.Name is informational post-T3.1: when Project is
			// set the controller computes the canonical name. Pre-populate
			// with a recognizable wrong value so we can prove the controller
			// did NOT use it.
			Namespace:     loopruntimev1.NamespaceSpec{Name: "WRONG-PLACEHOLDER-must-be-overridden"},
			NetworkPolicy: loopruntimev1.NetworkPolicyConfig{Isolate: true},
			Plan:          loopruntimev1.PlanStarter,
			ResourceQuota: &loopruntimev1.ResourceQuotaSpec{CPU: "8", Memory: "16Gi", Storage: "50Gi"},
		},
	}
}

var _ = Describe("EnvironmentController canonical namespace and 63-char overflow", Ordered, func() {

	Context("canonical three-segment namespace", func() {
		It("creates the composed namespace when Project=sample + Environment=production", func() {
			env := canonicalNamespaceEnvironment("sample", "production", "tn-canon")
			// Spec.Namespace.Name is filtered out by the CRD's `Optional`
			// validation but the controller recomputes from Project regardless.
			env.Spec.Namespace.Name = "tn-canon-production" // M1-shaped (wrong) — controller must override
			createWithParentTenant(env)

			Eventually(func(g Gomega) {
				var ns corev1.Namespace
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: composedName(naming.Namespace("tn-canon", "sample", "production")),
				}, &ns)).To(Succeed())
			}, timeout, interval).Should(Succeed())
		})

		AfterAll(func() {
			// Best-effort cleanup so re-runs (or sister describes) start clean.
			_ = k8sClient.Delete(ctx, &loopruntimev1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: composedName(naming.EnvironmentCRName("tn-canon", "sample", "production")), Namespace: "default"},
			})
		})
	})

	Context("a tenant that leaves no room for the namespace", func() {
		// Fixed by MEET-2026-07-02-002. The former ~50% flake was a
		// status-write concurrency bug: the environment reconcile persisted the
		// NameTooLong condition via a refetch-then-restore Status().Update that
		// silently dropped the condition on an optimistic-concurrency conflict
		// (return nil, no requeue), and the phase never reached Pending so a
		// later delete hit an absent Empty→Deleting SM edge. Root-cause fix:
		// single-status-writer merge-patch (Status().Patch(MergeFrom(base))) +
		// requeue-on-conflict + the additive SM edge. Proven deterministically
		// in operators/internal/environment/environment_controller_conflict_test.go
		// (fake-client conflict injection) — this envtest spec is now the
		// end-to-end corroboration, no longer quarantined.
		It("sets Status condition NameTooLong without requeue when the namespace cannot fit", func() {
			// `loop-runtime-` (13) + the tenant (44) + `-` + the 12-character hash = 70 > 63.
			env := canonicalNamespaceEnvironment(
				"production-data-pipeline-v2",
				"staging-canary-experiment",
				overflowTenant,
			)
			env.Name = "tn-overflow-staging-canary-experiment"
			Expect(k8sClient.Create(ctx, env)).To(Succeed())

			// Reconcile must NOT requeue indefinitely; assert NameTooLong condition appears.
			Eventually(func(g Gomega) {
				var fetched loopruntimev1.Environment
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: "tn-overflow-staging-canary-experiment", Namespace: "default",
				}, &fetched)).To(Succeed())
				var found bool
				for _, c := range fetched.Status.Conditions {
					if c.Type == "NamespaceReady" && c.Status == metav1.ConditionFalse && c.Reason == "NameTooLong" {
						found = true
						break
					}
				}
				g.Expect(found).To(BeTrue(),
					"expected NamespaceReady=False Reason=NameTooLong; got conditions: %+v",
					fetched.Status.Conditions)
			}, timeout, interval).Should(Succeed())

			// Sanity: no namespace of the tenant was created in any form.
			var namespaces corev1.NamespaceList
			Expect(k8sClient.List(ctx, &namespaces)).To(Succeed())
			for _, ns := range namespaces.Items {
				Expect(ns.Name).ToNot(ContainSubstring(overflowTenant), "an overflowing tenant must NOT get a namespace")
			}
		})

		AfterAll(func() {
			_ = k8sClient.Delete(ctx, &loopruntimev1.Environment{
				ObjectMeta: metav1.ObjectMeta{Name: "tn-overflow-staging-canary-experiment", Namespace: "default"},
			})
		})
	})
})

// composedName is the name a pkg/naming composer returned, failing the spec on its error.
func composedName(name string, err error) string {
	Expect(err).ToNot(HaveOccurred())
	return name
}

// defaultProjectNamespace is the namespace pkg/naming composes for env of tenant's default-project, the
// project the suite's tenants declare.
func defaultProjectNamespace(tenant, env string) string {
	return composedName(naming.Namespace(tenant, "default-project", env))
}

// defaultProjectCR is the Environment CR name pkg/naming composes for env of tenant's default-project.
func defaultProjectCR(tenant, env string) string {
	return composedName(naming.EnvironmentCRName(tenant, "default-project", env))
}
