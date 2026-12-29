// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/conditions"
	"github.com/getloopscale/loop-runtime/operators/operatortest"
)

// A team is born at sign-up on a cell that delivers through GitOps, before it has a project,
// and may be pinned to a cell that delivers by operator right after: a Gitea repository and
// an AppProject made at sign-up outlive the pin. The GitOps path is made only once an
// environment of the team is on it. The environment's entry changes the Tenant's spec, so
// the controller reconciles it with no other action, and the repository and the AppProject
// are there before the environment's first deploy.
var _ = Describe("Tenant of a GitOps cell before its first environment", Ordered, func() {
	const tenantName = "tn-gitops-on-demand"
	repo := "loop-runtime-tenant-" + tenantName
	appProject := func() bool {
		fakeArgoCDProvider.Mu.Lock()
		defer fakeArgoCDProvider.Mu.Unlock()
		_, ok := fakeArgoCDProvider.AppProjects[tenantName]
		return ok
	}

	BeforeAll(func() {
		Expect(k8sClient.Create(ctx, newTenant(tenantName, loopruntimev1.PlanStarter, []string{}))).To(Succeed())
	})

	AfterAll(func() {
		cleanupGoldenTenant(tenantName, []string{"production"})
	})

	It("makes no Gitea repository and no AppProject while no environment is on the GitOps path", func() {
		Eventually(func(g Gomega) {
			var tenant loopruntimev1.Tenant
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tenantName, Namespace: "default"}, &tenant)).To(Succeed())
			for _, c := range []string{conditions.TypeGitRepoReady, conditions.TypeArgoCDAppReady} {
				cond := conditions.GetCondition(tenant.Status.Conditions, c)
				g.Expect(cond).NotTo(BeNil(), "condition %s", c)
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "condition %s", c)
				g.Expect(cond.Reason).To(Equal("NoGitOpsEnvironment"), "condition %s", c)
			}
			g.Expect(tenant.Status.GitOpsRepo).To(BeEmpty())
		}, timeout, interval).Should(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(fakeGitProvider.HasRepo(repo)).To(BeFalse(), "a Gitea repository of the team")
			g.Expect(appProject()).To(BeFalse(), "an AppProject of the team")
		}, 5*time.Second, interval).Should(Succeed())
	})

	It("makes both once an environment of the team is on the GitOps path", func() {
		var tenant loopruntimev1.Tenant
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tenantName, Namespace: "default"}, &tenant)).To(Succeed())
		Expect(operatortest.UpdateWithRetry(ctx, k8sClient, &tenant, func() {
			tenant.Spec.Environments = append(tenant.Spec.Environments,
				loopruntimev1.TenantEnvironmentEntry{Name: "production", Cluster: "workload", Project: "default-project"})
		})).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(fakeGitProvider.HasRepo(repo)).To(BeTrue(), "the Gitea repository of the team")
			g.Expect(appProject()).To(BeTrue(), "the AppProject of the team")
			var got loopruntimev1.Tenant
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tenantName, Namespace: "default"}, &got)).To(Succeed())
			g.Expect(got.Status.GitOpsRepo).NotTo(BeEmpty())
			g.Expect(conditions.GetCondition(got.Status.Conditions, conditions.TypeGitRepoReady).Reason).To(Equal("RepoReady"))
		}, timeout, interval).Should(Succeed())
	})
})
