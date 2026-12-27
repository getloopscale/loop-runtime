// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenant

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/argocd"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

var argoApplications = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

// argoCluster is an API server with the platform CRDs and Argo CD's Application and
// AppProject, and no Argo CD controller: a finalizer on an Application holds its delete.
func argoCluster(t *testing.T) (client.Client, dynamic.Interface) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := loopruntimev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// The binaries come from KUBEBUILDER_ASSETS; operatortest, which finds them otherwise,
	// imports this package.
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), filepath.Join("testdata", "argocd-crds.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("envtest stop: %v", err)
		}
	})
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, dyn
}

func operatorDeliveryBlock(tenantName, cellID string) *loopruntimev1.EnvironmentDelivery {
	return &loopruntimev1.EnvironmentDelivery{
		Identity:         loopruntimev1.EnvironmentIdentity{TenantID: tenantName, ProjectID: "shop", EnvironmentUID: "0c000000-0000-4000-8000-0000000000e1"},
		CellID:           cellID,
		PlacementEpoch:   1,
		ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-starter"},
		Limits: loopruntimev1.EnvironmentLimits{
			MaxReplicas: 2, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"),
			ContainerEphemeralStorage: resource.MustParse("1Gi"),
		},
	}
}

// An environment the cell operator delivers keeps no Argo CD Application: one left from the
// GitOps path is removed without its resources (Argo CD's non-cascading deletion), so Argo CD
// stops syncing what the operator writes and the workload stays. This holds whether the
// tenant's cell delivers by operator or the entry alone carries the delivery block.
func TestTheApplicationOfAnOperatorDeliveredEnvironmentGoesAndItsWorkloadStays(t *testing.T) {
	c, dyn := argoCluster(t)
	ctx := context.Background()
	for _, ns := range []string{constants.DefaultArgoCDNamespace, constants.NamespacePlatformSystem} {
		if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	operatorCell := &loopruntimev1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: "cell-7", Namespace: constants.NamespacePlatformSystem},
		Spec: loopruntimev1.ClusterCredentialSpec{
			ClusterName: "loop-runtime-cell-7", APIServer: "https://127.0.0.1:6443", CellID: "cell-7",
			SecretRef: loopruntimev1.SecretReference{Name: "cell-7-kubeconfig", Namespace: constants.NamespacePlatformSystem},
			Scope:     loopruntimev1.CredentialScope{Operators: true}, Delivery: loopruntimev1.CellDeliveryOperator,
			RegistryWriter: &loopruntimev1.ClusterRegistryWriter{
				SecretRef: loopruntimev1.SecretReference{Name: "cell-7-registry-writer-kubeconfig", Namespace: constants.NamespacePlatformSystem},
			},
		},
	}
	if err := c.Create(ctx, operatorCell); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, tenant, cellID string }{
		{"a tenant of a cell that delivers by operator", "tn-orphan-cell", "cell-7"},
		{"an entry with a delivery block on a GitOps cell", "tn-orphan-entry", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blockCell := tc.cellID
			if blockCell == "" {
				blockCell = "cell-0"
			}
			tenant := &loopruntimev1.Tenant{
				ObjectMeta: metav1.ObjectMeta{Name: tc.tenant, Namespace: "default"},
				Spec: loopruntimev1.TenantSpec{
					CellID: tc.cellID,
					Plan:   loopruntimev1.PlanStarter,
					GitOps: loopruntimev1.GitOpsSpec{RepoName: "loop-runtime-tenant-" + tc.tenant, Branch: "main"},
					Environments: []loopruntimev1.TenantEnvironmentEntry{
						{Name: "production", Cluster: "workload", Project: "shop", Delivery: operatorDeliveryBlock(tc.tenant, blockCell)},
					},
				},
				Status: loopruntimev1.TenantStatus{GitOpsRepo: "http://gitea.example/" + tc.tenant + ".git"},
			}
			appName, err := naming.ArgoAppName(tc.tenant, "shop", "production")
			if err != nil {
				t.Fatal(err)
			}
			workloadNS, err := canonicalDestNamespace(tc.tenant, "shop", "production")
			if err != nil {
				t.Fatal(err)
			}

			// What the GitOps path left: the Application, with the finalizer that makes its
			// delete cascade, and the Deployment it synced.
			if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: workloadNS}}); err != nil {
				t.Fatal(err)
			}
			labels := map[string]string{"app": "web"}
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: workloadNS},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: labels},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: labels},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "registry.example/web@sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"}}},
					},
				},
			}
			if err := c.Create(ctx, deployment); err != nil {
				t.Fatal(err)
			}
			app := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
				"metadata": map[string]any{
					"name": appName, "namespace": constants.DefaultArgoCDNamespace,
					"labels":     map[string]any{constants.LabelTenant: tc.tenant},
					"finalizers": []any{constants.ArgoCDResourcesFinalizer},
				},
				"spec": map[string]any{"destination": map[string]any{"namespace": workloadNS}},
			}}
			if _, err := dyn.Resource(argoApplications).Namespace(constants.DefaultArgoCDNamespace).Create(ctx, app, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}

			r := &TenantReconciler{Client: c, ArgoCDProvisioner: argocd.NewRealProvisioner(constants.DefaultArgoCDNamespace, dyn)}
			if err := r.reconcileArgoCDApp(ctx, tenant); err != nil {
				t.Fatalf("reconcileArgoCDApp: %v", err)
			}

			deadline := time.Now().Add(10 * time.Second)
			for {
				left, err := dyn.Resource(argoApplications).Namespace(constants.DefaultArgoCDNamespace).Get(ctx, appName, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if time.Now().After(deadline) {
					t.Fatalf("the Application %s of an environment the cell operator delivers is still there (finalizers %v, deleting %v), want it removed",
						appName, left.GetFinalizers(), left.GetDeletionTimestamp() != nil)
				}
				time.Sleep(200 * time.Millisecond)
			}
			var kept appsv1.Deployment
			if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), &kept); err != nil {
				t.Fatalf("the Deployment the Application synced: %v, want it kept for the cell operator", err)
			}
			if kept.DeletionTimestamp != nil {
				t.Fatal("the Deployment the Application synced is being deleted, want it kept for the cell operator")
			}
		})
	}
}
