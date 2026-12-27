// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/conditions"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// deliveryBlock is the delivery record of an environment the cell's operator delivers.
func deliveryBlock(tenantName, cellID string) *loopruntimev1.EnvironmentDelivery {
	return &loopruntimev1.EnvironmentDelivery{
		Identity:         loopruntimev1.EnvironmentIdentity{TenantID: tenantName, ProjectID: "default-project", EnvironmentUID: "0c000000-0000-4000-8000-0000000000d1"},
		CellID:           cellID,
		PlacementEpoch:   1,
		ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-starter"},
		Limits: loopruntimev1.EnvironmentLimits{
			MaxReplicas: 2, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"),
			ContainerEphemeralStorage: resource.MustParse("1Gi"),
		},
	}
}

// cellCredential records how a cell receives its releases, the record the API places tenants
// by.
func cellCredential(cellID string, delivery loopruntimev1.CellDelivery) *loopruntimev1.ClusterCredential {
	ns := constants.NamespacePlatformSystem
	cc := &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: cellID, Namespace: ns},
		Spec: loopruntimev1.ClusterCredentialSpec{
			ClusterName: "loop-runtime-" + cellID, APIServer: "https://127.0.0.1:6443", CellID: cellID,
			SecretRef: loopruntimev1.SecretReference{Name: cellID + "-kubeconfig", Namespace: ns},
			Scope:     loopruntimev1.CredentialScope{Operators: true},
			Delivery:  delivery,
		},
	}
	// The CRD refuses an Operator cell's credential that names no registry writer.
	if delivery == loopruntimev1.CellDeliveryOperator {
		cc.Spec.RegistryWriter = &loopruntimev1.ClusterRegistryWriter{
			SecretRef: loopruntimev1.SecretReference{Name: cellID + "-registry-writer-kubeconfig", Namespace: ns},
		}
	}
	return cc
}

func ensurePlatformNamespace() {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: constants.NamespacePlatformSystem}}
	if err := k8sClient.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred())
	}
}

// A team of a cell that delivers by operator gets no GitOps path: no Gitea repository, no
// Argo CD AppProject and no Application, and its Tenant names no repository. The two
// conditions of that path say why, so the Tenant still becomes Active.
var _ = Describe("Tenant of a cell that delivers by operator", Ordered, func() {
	const (
		tenantName = "tn-operator-cell"
		cellID     = "cell-7"
	)

	BeforeAll(func() {
		ensurePlatformNamespace()
		Expect(k8sClient.Create(ctx, cellCredential(cellID, loopruntimev1.CellDeliveryOperator))).To(Succeed())
		tenant := newTenant(tenantName, loopruntimev1.PlanStarter, []string{"production"})
		tenant.Spec.CellID = cellID
		tenant.Spec.Environments[0].Delivery = deliveryBlock(tenantName, cellID)
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
	})

	AfterAll(func() {
		cleanupGoldenTenant(tenantName, []string{"production"})
		_ = k8sClient.Delete(ctx, cellCredential(cellID, loopruntimev1.CellDeliveryOperator))
	})

	It("creates no Gitea repository, no AppProject and no Application for the team", func() {
		// The tenant controller has run its GitOps steps once both conditions are written.
		Eventually(func(g Gomega) {
			var tenant loopruntimev1.Tenant
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tenantName, Namespace: "default"}, &tenant)).To(Succeed())
			g.Expect(conditions.GetCondition(tenant.Status.Conditions, conditions.TypeArgoCDAppReady)).NotTo(BeNil())
		}, timeout, interval).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(fakeGitProvider.HasRepo("loop-runtime-tenant-"+tenantName)).To(BeFalse(), "a Gitea repository of the team")
			fakeArgoCDProvider.Mu.Lock()
			defer fakeArgoCDProvider.Mu.Unlock()
			_, project := fakeArgoCDProvider.AppProjects[tenantName]
			g.Expect(project).To(BeFalse(), "an AppProject of the team")
			for name, app := range fakeArgoCDProvider.Applications {
				g.Expect(app.TenantID).NotTo(Equal(tenantName), "Application %s of the team", name)
			}
		}, 5*time.Second, interval).Should(Succeed())
	})
	It("reports the GitOps path as not used, for the cell operator delivers the team", func() {
		Eventually(func(g Gomega) {
			var tenant loopruntimev1.Tenant
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tenantName, Namespace: "default"}, &tenant)).To(Succeed())
			for _, c := range []string{conditions.TypeGitRepoReady, conditions.TypeArgoCDAppReady} {
				cond := conditions.GetCondition(tenant.Status.Conditions, c)
				g.Expect(cond).NotTo(BeNil(), "condition %s", c)
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "condition %s", c)
				g.Expect(cond.Reason).To(Equal("DeliveredByTheCellOperator"), "condition %s", c)
			}
			g.Expect(tenant.Status.GitOpsRepo).To(BeEmpty())
		}, timeout, interval).Should(Succeed())
	})

})

// On a cell that delivers through GitOps, an environment whose entry carries a delivery
// block is not on the GitOps path either: the environment controller reports the mismatch,
// and no Application syncs a namespace the cell operator would own. Its sibling without a
// block keeps its Application.
var _ = Describe("Tenant with an environment of the delivery path", Ordered, func() {
	const tenantName = "tn-mixed-delivery"

	BeforeAll(func() {
		tenant := newTenant(tenantName, loopruntimev1.PlanStarter, []string{"production", "staging"})
		tenant.Spec.Environments[1].Delivery = deliveryBlock(tenantName, "cell-0")
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
	})

	AfterAll(func() {
		cleanupGoldenTenant(tenantName, []string{"production", "staging"})
	})

	It("keeps the Application of the GitOps environment and makes none for the other", func() {
		Eventually(func(g Gomega) {
			fakeArgoCDProvider.Mu.Lock()
			defer fakeArgoCDProvider.Mu.Unlock()
			var envs []string
			for _, app := range fakeArgoCDProvider.Applications {
				if app.TenantID == tenantName {
					envs = append(envs, app.Environment)
				}
			}
			g.Expect(envs).To(ConsistOf("production"))
		}, timeout, interval).Should(Succeed())
	})
})
