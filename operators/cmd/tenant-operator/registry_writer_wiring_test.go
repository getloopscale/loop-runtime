// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/conditions"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/planentitlements"
)

const (
	wiredTenant = "tn-wired-cell"
	wiredCell   = "cell-1"
)

var wiredIdentity = loopruntimev1.EnvironmentIdentity{TenantID: wiredTenant, ProjectID: "shop", EnvironmentUID: "0c000000-0000-4000-8000-0000000000e1"}

// The tenant operator as main builds it (setupControllers on a manager with
// managerCacheOptions), on a management API server, with a cell on a second one that runs the
// delivery contract of the admission-policies chart. A team pinned to the cell, which
// delivers by operator, gets its environment registered in the cell by the registry writer:
// the token the bootstrap issued, read from the Secret its ClusterCredential names.
func TestTheTenantOperatorRegistersAnEnvironmentOfAnOperatorCellInTheCell(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cell := celltest.Start(t)
	mgmtCfg := startManagement(t)
	mgmt, err := client.New(mgmtCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	// The cell: the tenant's priority class, and the registry writer's first token, which the
	// bootstrap issues (infra/helmfile/scripts/lib/registry-writer-kubeconfig.sh).
	priority := planentitlements.For(loopruntimev1.PlanStarter).Priority
	mustCreate(ctx, t, cell.Admin, &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: priority.Name}, Value: priority.Value})
	writerKubeconfig := kubeconfigWithToken(t, cell.Config, registryWriterToken(ctx, t, cell.Config))
	// The GitOps path's identity is not the subject here: the tenant controller reads the
	// priority class with it, and the cell refuses it every write of the registry
	// (internal/deliveryadmission).
	runtimeKubeconfig := kubeconfigOf(t, cell.Config)

	// The management cluster: the cell's credential and its two Secrets, then the team.
	ns := constants.NamespacePlatformSystem
	mustCreate(ctx, t, mgmt,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: wiredCell + "-kubeconfig", Namespace: ns}, Data: map[string][]byte{"kubeconfig": runtimeKubeconfig}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: wiredCell + "-registry-writer-kubeconfig", Namespace: ns}, Data: map[string][]byte{"kubeconfig": writerKubeconfig}},
		&loopruntimev1.ClusterCredential{
			ObjectMeta: metav1.ObjectMeta{Name: wiredCell, Namespace: ns},
			Spec: loopruntimev1.ClusterCredentialSpec{
				ClusterName: "loop-runtime-" + wiredCell, APIServer: cell.Config.Host, CellID: wiredCell,
				SecretRef: loopruntimev1.SecretReference{Name: wiredCell + "-kubeconfig", Namespace: ns},
				Scope:     loopruntimev1.CredentialScope{Operators: true},
				Delivery:  loopruntimev1.CellDeliveryOperator,
				RegistryWriter: &loopruntimev1.ClusterRegistryWriter{
					SecretRef: loopruntimev1.SecretReference{Name: wiredCell + "-registry-writer-kubeconfig", Namespace: ns},
				},
			},
		},
	)

	startTenantOperator(ctx, t, mgmtCfg)
	mustCreate(ctx, t, mgmt, wiredTenantCR())

	// The registry writer registers the environment before it creates the namespace, naming
	// none on the first pass, and names the namespace once it exists: the registration is
	// awaited until it names one, not taken at its first write.
	var reg *loopruntimev1.EnvironmentRegistration
	deadline := time.Now().Add(2 * time.Minute)
	for reg == nil || len(reg.Spec.Namespaces) == 0 {
		var list loopruntimev1.EnvironmentRegistrationList
		if err := cell.Admin.List(ctx, &list, client.InNamespace(celltest.PlatformNamespace)); err != nil {
			t.Fatal(err)
		}
		for i := range list.Items {
			if list.Items[i].Spec.Identity == wiredIdentity {
				reg = &list.Items[i]
			}
		}
		if reg == nil && time.Now().After(deadline) {
			t.Fatalf("no registration of the environment reached the cell: %s", environmentState(ctx, t, mgmt))
		}
		if reg != nil && len(reg.Spec.Namespaces) == 0 && time.Now().After(deadline) {
			t.Fatalf("the registration never named the environment's namespace: %+v; %s", reg.Spec, environmentState(ctx, t, mgmt))
		}
		time.Sleep(250 * time.Millisecond)
	}
	if reg.Spec.CellID != wiredCell || reg.Spec.Epoch != 1 || len(reg.Spec.Namespaces) != 1 {
		t.Fatalf("the registration is %+v, want the cell, epoch 1 and one namespace of the delivery record", reg.Spec)
	}
	authorized := reg.Spec.Namespaces[0]
	got := &corev1.Namespace{}
	if err := cell.Admin.Get(ctx, client.ObjectKey{Name: authorized.Name}, got); err != nil {
		t.Fatalf("the namespace the registration authorizes: %v", err)
	}
	if string(got.UID) != authorized.UID {
		t.Errorf("the registration authorizes namespace %s of UID %s, the cell holds UID %s", authorized.Name, authorized.UID, got.UID)
	}
}

// startManagement starts the management API server with the operators' CRDs and Argo CD's,
// which the tenant controller lists the team's Applications of.
func startManagement(t *testing.T) *rest.Config {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), filepath.Join("..", "..", "internal", "tenant", "testdata", "argocd-crds.yaml")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: os.Getenv("KUBEBUILDER_ASSETS"),
	}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		t.Fatalf("start the management envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop the management envtest: %v", err)
		}
	})
	return cfg
}

// startTenantOperator runs the operator as main does, but for the flags: no leader election,
// no metrics or probe listener.
func startTenantOperator(ctx context.Context, t *testing.T, mgmtCfg *rest.Config) {
	t.Helper()
	cacheOpts, err := managerCacheOptions()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(mgmtCfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Cache:                  cacheOpts,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The build cluster and cell-0 are the management cluster here; the Gitea URL answers
	// nothing, and the team of an operator cell never reaches it.
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, kubeconfigOf(t, mgmtCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setupControllers(mgr, config{
		GiteaURL: "http://127.0.0.1:1", GiteaToken: "unused", GiteaOrg: "loop-runtime", ArgoCDNamespace: "argocd",
		BuildKubeconfig: kubeconfig, Cell0Kubeconfig: kubeconfig, RegistryCIDRs: []string{"10.0.0.0/8"},
	}); err != nil {
		t.Fatalf("setupControllers: %v", err)
	}
	ctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("the manager stopped with %v", err)
		}
	})
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("the manager's cache never synced")
	}
}

// wiredTenantCR is the team as the API writes it once an admin pins it to the cell and it
// registers an environment there: its entry carries the delivery record.
func wiredTenantCR() *loopruntimev1.Tenant {
	return &loopruntimev1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: wiredTenant, Namespace: constants.NamespacePlatformSystem},
		Spec: loopruntimev1.TenantSpec{
			DisplayName: "Wired tenant", Plan: loopruntimev1.PlanStarter, CellID: wiredCell,
			GitOps:  loopruntimev1.GitOpsSpec{RepoName: "loop-runtime-tenant-" + wiredTenant, Branch: "main"},
			Preview: loopruntimev1.PreviewSpec{MaxEnvironments: 3, TTLHours: 48},
			Limits: loopruntimev1.ResourceLimits{
				MaxCPU: resource.MustParse("8"), MaxMemory: resource.MustParse("16Gi"), MaxStorage: resource.MustParse("50Gi"), MaxBuildConcurrency: 2,
			},
			Environments: []loopruntimev1.TenantEnvironmentEntry{{
				Name: "production", Cluster: wiredCell, Project: wiredIdentity.ProjectID,
				Delivery: &loopruntimev1.EnvironmentDelivery{
					Identity: wiredIdentity, CellID: wiredCell, PlacementEpoch: 1,
					ExecutionProfile: loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: planentitlements.For(loopruntimev1.PlanStarter).Priority.Name},
					Limits: loopruntimev1.EnvironmentLimits{
						MaxReplicas: 2, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"), ContainerEphemeralStorage: resource.MustParse("1Gi"),
					},
				},
			}},
		},
	}
}

// environmentState says where the team stands: its conditions, and each environment's
// namespace condition, which carries the reconcile's error.
func environmentState(ctx context.Context, t *testing.T, mgmt client.Client) string {
	t.Helper()
	var b strings.Builder
	tenant := &loopruntimev1.Tenant{}
	if err := mgmt.Get(ctx, client.ObjectKey{Namespace: constants.NamespacePlatformSystem, Name: wiredTenant}, tenant); err != nil {
		fmt.Fprintf(&b, "tenant: %v; ", err)
	}
	for _, c := range tenant.Status.Conditions {
		if c.Status != metav1.ConditionTrue {
			fmt.Fprintf(&b, "tenant %s=%s (%s: %s); ", c.Type, c.Status, c.Reason, c.Message)
		}
	}
	var envs loopruntimev1.EnvironmentList
	if err := mgmt.List(ctx, &envs, client.InNamespace(constants.NamespacePlatformSystem)); err != nil {
		fmt.Fprintf(&b, "environments: %v", err)
	}
	if len(envs.Items) == 0 {
		b.WriteString("no Environment was created")
	}
	for _, env := range envs.Items {
		cond := meta.FindStatusCondition(env.Status.Conditions, conditions.TypeEnvNamespaceReady)
		fmt.Fprintf(&b, "environment %s: %+v", env.Name, cond)
	}
	return b.String()
}

// registryWriterToken is the registry writer's bound token, as the bootstrap issues it.
func registryWriterToken(ctx context.Context, t *testing.T, cfg *rest.Config) string {
	t.Helper()
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	seconds := int64(24 * time.Hour / time.Second)
	tok, err := cs.CoreV1().ServiceAccounts(celltest.PlatformNamespace).CreateToken(ctx, celltest.RegistrySA,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &seconds}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("the registry writer's first token: %v", err)
	}
	return tok.Status.Token
}

// kubeconfigWithToken is a kubeconfig for the API server of cfg that authenticates with token.
func kubeconfigWithToken(t *testing.T, cfg *rest.Config, token string) []byte {
	t.Helper()
	return writeKubeconfig(t, cfg, &clientcmdapi.AuthInfo{Token: token})
}

// kubeconfigOf is a kubeconfig with the client certificate of cfg, an envtest admin.
func kubeconfigOf(t *testing.T, cfg *rest.Config) []byte {
	t.Helper()
	return writeKubeconfig(t, cfg, &clientcmdapi.AuthInfo{ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData})
}

func writeKubeconfig(t *testing.T, cfg *rest.Config, user *clientcmdapi.AuthInfo) []byte {
	t.Helper()
	kc := clientcmdapi.NewConfig()
	kc.Clusters["c"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["u"] = user
	kc.Contexts["c"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	kc.CurrentContext = "c"
	out, err := clientcmd.Write(*kc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mustCreate(ctx context.Context, t *testing.T, c client.Client, objs ...client.Object) {
	t.Helper()
	for _, obj := range objs {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
	}
}
