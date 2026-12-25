//go:build envtest

// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package apirbac_test proves that loop-runtime-api works on the core cluster with the RBAC
// its chart renders, and with nothing more (#1374).
//
// The test renders charts/loop-runtime-api with the Helmfile bootstrap values, applies its
// ServiceAccount, ClusterRole, Role and bindings to an envtest API server, and then drives
// the API's own Kubernetes adapters through a kubeconfig that impersonates the
// ServiceAccount. Every call the API makes on core must succeed; the grants the chart used
// to carry (cluster-wide Secrets and ConfigMaps, every platform CR) must be denied.
//
// Run: KUBEBUILDER_ASSETS=<setup-envtest path> go test -tags envtest ./internal/k8s/apirbac/
// with helm on PATH.
package apirbac_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/getloopscale/loop-runtime/pkg/chartcopy"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/getloopscale/loop-runtime/api/internal/environments/environmentsadapter"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/secretsync"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/tenancy"
	"github.com/getloopscale/loop-runtime/api/internal/k8s/workload"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/placement/placementadapter"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release/argocd"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/domain"
)

const (
	controlPlaneNamespace = "loop-runtime-system"
	apiServiceAccount     = "loop-runtime-api"
	apiUser               = "system:serviceaccount:" + controlPlaneNamespace + ":" + apiServiceAccount

	tenantID = "tn-rbac"
	project  = "shop"
	env      = "production"
	cellID   = "cell-0"
)

var apiGroups = []string{"system:serviceaccounts", "system:serviceaccounts:" + controlPlaneNamespace, "system:authenticated"}

type harness struct {
	admin         client.Client
	adminCfg      *rest.Config
	apiCfg        *rest.Config
	apiKubeconfig string
	adminKubecfg  string
}

func TestLoopRuntimeAPIRunsOnCoreWithTheChartRBAC(t *testing.T) {
	h := start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Before the chart's RBAC exists the identity can do nothing: the server enforces RBAC,
	// so every success below is the chart's grant and not an open authorizer.
	if allowed := h.can(ctx, t, authorizationv1.ResourceAttributes{
		Namespace: controlPlaneNamespace, Group: apiv1.GroupVersion.Group, Resource: "tenants", Verb: "get",
	}); allowed {
		t.Fatal("the API identity may get Tenants before any RBAC is applied; the envtest authorizer is not enforcing RBAC")
	}
	h.applyChartRBAC(ctx, t)

	t.Run("tenant CRs", func(t *testing.T) { h.tenantCRs(ctx, t) })
	t.Run("application and preview CRs", func(t *testing.T) { h.workloadCRs(ctx, t) })
	t.Run("environment readiness and cell pin", func(t *testing.T) { h.environmentAndCell(ctx, t) })
	t.Run("cell discovery and edge routes", func(t *testing.T) { h.cellsAndRoutes(ctx, t) })
	t.Run("ArgoCD token Secret", func(t *testing.T) { h.argoCDToken(ctx, t) })
	t.Run("secret-sync Secrets", func(t *testing.T) { h.secretSync(ctx, t) })
	t.Run("administrative eviction", func(t *testing.T) { h.eviction(ctx, t) })
	t.Run("grants it no longer holds", func(t *testing.T) { h.denied(ctx, t) })
}

func start(t *testing.T) *harness {
	t.Helper()
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{repoPath(t, "operators", "config", "crd", "bases")},
		CRDs:                  []*apiextensionsv1.CustomResourceDefinition{externalSecretCRD()},
		ErrorIfCRDPathMissing: true,
	}
	adminCfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := apiv1.AddToScheme(scheme); err != nil {
		t.Fatalf("runtime.getloopscale.com scheme: %v", err)
	}
	admin, err := client.New(adminCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("admin client: %v", err)
	}
	apiCfg := rest.CopyConfig(adminCfg)
	apiCfg.Impersonate = rest.ImpersonationConfig{UserName: apiUser, Groups: apiGroups}

	dir := t.TempDir()
	h := &harness{
		admin:         admin,
		adminCfg:      adminCfg,
		apiCfg:        apiCfg,
		apiKubeconfig: writeKubeconfig(t, filepath.Join(dir, "api.kubeconfig"), adminCfg, true),
		adminKubecfg:  writeKubeconfig(t, filepath.Join(dir, "admin.kubeconfig"), adminCfg, false),
	}
	for _, ns := range []string{controlPlaneNamespace, "argocd", workloadNamespace(t)} {
		h.create(context.Background(), t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}
	return h
}

// applyChartRBAC renders the chart the way the Helmfile bootstrap installs it on core and
// applies its identity and RBAC documents.
func (h *harness) applyChartRBAC(ctx context.Context, t *testing.T) {
	t.Helper()
	// A copy with its dependency built, outside the repository (pkg/chartcopy, #1503).
	chart, err := chartcopy.Copy(t.TempDir(), repoPath(t, "charts", "loop-runtime-api"))
	if err != nil {
		t.Fatal(err)
	}
	out := run(t, "helm", "template", "loop-runtime-api", chart,
		"--namespace", controlPlaneNamespace, "-f", filepath.Join(chart, "values-bootstrap.yaml"))

	applied := map[string]int{}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		obj := unstructured.Unstructured{Object: map[string]any{}}
		if err := dec.Decode(&obj.Object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode the rendered chart: %v", err)
		}
		switch obj.GetKind() {
		case "ServiceAccount", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding":
		default:
			continue
		}
		if obj.GetNamespace() == "" && (obj.GetKind() == "ServiceAccount" || obj.GetKind() == "Role" || obj.GetKind() == "RoleBinding") {
			obj.SetNamespace(controlPlaneNamespace)
		}
		h.create(ctx, t, &obj)
		applied[obj.GetKind()]++
	}
	for _, kind := range []string{"ServiceAccount", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding"} {
		if applied[kind] == 0 {
			t.Fatalf("the rendered chart has no %s; applied %v", kind, applied)
		}
	}
}

func (h *harness) tenantCRs(ctx context.Context, t *testing.T) {
	mgr, err := tenancy.NewTenantCRManager(h.apiKubeconfig, "", 2)
	must(t, err, "build TenantCRManager")
	must(t, mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "starter", CellID: cellID}), "create the Tenant (get, create)")
	must(t, mgr.EnsureTenant(ctx, tenantID, ports.TenantCRSpec{Plan: "pro", CellID: cellID}), "change the plan (get, server-side apply)")
	must(t, mgr.AddEnvironment(ctx, tenantID, project, env), "add an environment (get, update)")
	if _, err := mgr.ListEnvironments(ctx, tenantID); err != nil {
		t.Errorf("list environments (get): %v", err)
	}
	ok, err := mgr.HasProjectEnvironment(ctx, tenantID, project, env)
	must(t, err, "read an environment (get)")
	if !ok {
		t.Error("the environment the API added is not on the Tenant")
	}
}

func (h *harness) workloadCRs(ctx context.Context, t *testing.T) {
	mgr, err := tenancy.NewTenantCRManager(h.apiKubeconfig, "", 2)
	must(t, err, "build TenantCRManager")
	apps := workload.NewApplicationCRManager(mgr.Client, "")
	input := workload.LoopRuntimeApplicationInput{
		TenantID: tenantID, Project: project, Environment: env, AppName: "web", ServiceName: "web", ServicePort: 8080,
	}
	must(t, apps.EnsureLoopRuntimeApplication(ctx, input), "create the LoopRuntimeApplication (get, create)")
	input.ServicePort = 8081
	must(t, apps.EnsureLoopRuntimeApplication(ctx, input), "update the LoopRuntimeApplication (get, update)")

	previews := workload.NewPreviewCRManager(mgr.Client)
	spec := workload.PreviewCRSpec{
		Name: "pr-rbac-7", TenantID: tenantID, ProjectID: project, PRNumber: 7, Branch: "feature",
		ReleaseID: "rel-1", ExpiresAt: time.Now().Add(time.Hour), PublicURL: "https://pr-7.example.test",
	}
	must(t, previews.EnsurePreviewCR(ctx, spec), "create the PreviewEnvironment (create)")
	spec.ReleaseID = "rel-2"
	must(t, previews.EnsurePreviewCR(ctx, spec), "update the PreviewEnvironment (create, get, update)")
	if _, err := previews.GetPhases(ctx, []string{spec.Name}); err != nil {
		t.Errorf("read the preview phase (get): %v", err)
	}
	must(t, previews.DeletePreviewCR(ctx, tenantID, project, 7), "delete the PreviewEnvironment (list, delete)")
}

func (h *harness) environmentAndCell(ctx context.Context, t *testing.T) {
	dyn := h.apiDynamic(t)
	if _, err := environmentsadapter.NewEnvironmentCRReader(dyn, controlPlaneNamespace).IsReady(ctx, tenantID, project, env); err != nil {
		t.Errorf("read the Environment CR (get): %v", err)
	}
	must(t, placementadapter.NewTenantCRCellPatcher(dyn, controlPlaneNamespace).PatchTenantCellID(ctx, tenantID, cellID),
		"pin the tenant's cell (merge patch)")
}

func (h *harness) cellsAndRoutes(ctx context.Context, t *testing.T) {
	h.create(ctx, t, &apiv1.ClusterCredential{
		ObjectMeta: metav1.ObjectMeta{Name: cellID, Namespace: controlPlaneNamespace},
		Spec: apiv1.ClusterCredentialSpec{
			ClusterName: cellID, APIServer: "https://cell-0.example.test", CellID: cellID,
			SecretRef: apiv1.SecretReference{Name: "cell-0-kubeconfig", Namespace: controlPlaneNamespace},
			Scope:     apiv1.CredentialScope{ArgoCD: true, Operators: true},
		},
	})
	h.create(ctx, t, &apiv1.ExposedRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-route", Namespace: controlPlaneNamespace,
			Labels: map[string]string{"runtime.getloopscale.com/tenant": tenantID},
		},
		Spec: apiv1.ExposedRouteSpec{
			ApplicationRef: "web", Hostname: "web.example.test", ServiceRef: apiv1.ServiceRef{Name: "web", Port: 8080},
		},
	})
	store, err := placement.NewK8sCellStore(h.apiCfg, controlPlaneNamespace)
	must(t, err, "build K8sCellStore")
	if _, err := store.LoadCells(ctx); err != nil {
		t.Errorf("list ClusterCredentials: %v", err)
	}
	routes, err := placement.NewK8sEdgeRouteSource(h.apiCfg, controlPlaneNamespace)
	must(t, err, "build K8sEdgeRouteSource")
	got, err := routes.ListEdgeRoutes(ctx)
	must(t, err, "list ExposedRoutes")
	if len(got) != 1 {
		t.Errorf("ListEdgeRoutes returned %d routes, want the 1 seeded", len(got))
	}
}

func (h *harness) argoCDToken(ctx context.Context, t *testing.T) {
	h.create(ctx, t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "argocd-refresh-credentials", Namespace: controlPlaneNamespace},
		Data:       map[string][]byte{"argocd-account-token": []byte("account-token")},
	})
	var minted atomic.Int32
	var issued atomic.Value // the last token ArgoCD minted
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/account/loop-runtime-api/token" {
			http.NotFound(w, r)
			return
		}
		token := shortLivedJWT(int(minted.Add(1)))
		issued.Store(token)
		_ = json.NewEncoder(w).Encode(map[string]string{"token": token})
	}))
	defer argo.Close()

	kube, err := kubernetes.NewForConfig(h.apiCfg)
	must(t, err, "API clientset")
	provider, err := argocd.NewKubeMintingTokenProvider(argocd.KubeMintingConfig{ArgoCDBaseURL: argo.URL, KubeClient: kube})
	must(t, err, "build the token provider (get loop-runtime-api-tokens)")
	must(t, provider.Refresh(), "first mint (get argocd-refresh-credentials, create loop-runtime-api-tokens)")
	must(t, provider.Refresh(), "second mint (get, update loop-runtime-api-tokens)")

	var tokens corev1.Secret
	must(t, h.admin.Get(ctx, client.ObjectKey{Namespace: controlPlaneNamespace, Name: "loop-runtime-api-tokens"}, &tokens),
		"read the token Secret")
	if n := minted.Load(); n != 2 {
		t.Fatalf("ArgoCD minted %d tokens, want 2: the second Refresh must mint and update the Secret", n)
	}
	if got := string(tokens.Data["argocd-token"]); got != issued.Load() {
		t.Errorf("loop-runtime-api-tokens does not hold the second mint")
	}
}

// shortLivedJWT is a token that expires inside the provider's refresh threshold, so the
// next Refresh mints again instead of keeping the cached one.
func shortLivedJWT(n int) string {
	enc := base64.RawURLEncoding
	payload := fmt.Sprintf(`{"exp":%d,"jti":"%d"}`, time.Now().Add(time.Hour).Unix(), n)
	return enc.EncodeToString([]byte(`{"alg":"none"}`)) + "." + enc.EncodeToString([]byte(payload)) + ".sig"
}

type staticCell string

func (c staticCell) GetTenantCellID(context.Context, string) (string, error) { return string(c), nil }

func (h *harness) secretSync(ctx context.Context, t *testing.T) {
	// The runtime side is the cell, reached with the cell's own identity: the admin
	// kubeconfig stands in for it. Only the core side runs as the API.
	mgr, err := secretsync.NewSecretK8sManager(h.apiKubeconfig, "", h.adminKubecfg, "", cellID, staticCell(cellID))
	must(t, err, "build SecretK8sManager")
	ref := ports.SecretRef{TenantID: tenantID, Project: project, Environment: env, App: "web", Name: "API_KEY"}
	must(t, mgr.CreateSecret(ctx, ref, "one"), "write the tenant secret (get, create)")
	must(t, mgr.CreateSecret(ctx, ref, "two"), "rewrite the tenant secret (get, update)")
	must(t, mgr.DeleteSecret(ctx, ref), "delete the tenant secret (delete)")
}

func (h *harness) eviction(ctx context.Context, t *testing.T) {
	h.create(ctx, t, &apiv1.Environment{
		ObjectMeta: metav1.ObjectMeta{Name: "rbac-env", Namespace: controlPlaneNamespace},
		Spec: apiv1.EnvironmentCRSpec{
			TenantRef: apiv1.TenantRef{Name: tenantID}, Environment: env, Project: project, Plan: apiv1.PlanStarter,
			Namespace: apiv1.NamespaceSpec{Name: workloadNamespace(t)},
		},
	})
	// A finalizer on every platform CR of the namespace, so the eviction's last pass has to
	// clear them with a merge patch as the API: without one the delete alone removes the
	// object and the patch grant is never exercised.
	adminDyn, err := dynamic.NewForConfig(h.adminCfg)
	must(t, err, "admin dynamic client")
	held := 0
	for _, resource := range []string{"exposedroutes", "loopruntimeapplications", "environments", "tenants"} {
		gvr := schema.GroupVersionResource{Group: apiv1.GroupVersion.Group, Version: apiv1.GroupVersion.Version, Resource: resource}
		list, err := adminDyn.Resource(gvr).Namespace(controlPlaneNamespace).List(ctx, metav1.ListOptions{})
		must(t, err, "list "+resource)
		for _, item := range list.Items {
			_, err := adminDyn.Resource(gvr).Namespace(controlPlaneNamespace).Patch(ctx, item.GetName(), types.MergePatchType,
				[]byte(`{"metadata":{"finalizers":["rbac-envtest.getloopscale.com/hold"]}}`), metav1.PatchOptions{})
			must(t, err, "hold "+resource+"/"+item.GetName())
			held++
		}
	}
	if held < 4 {
		t.Fatalf("%d platform CRs carry the test finalizer, want at least the 4 the tenant owns", held)
	}
	evictor, err := tenancy.NewTenantK8sEvictor(tenancy.EvictorConfig{
		Mgmt:    tenancy.ClusterAccess{Kubeconfig: h.apiKubeconfig},
		Build:   tenancy.ClusterAccess{Kubeconfig: h.adminKubecfg},
		Runtime: tenancy.ClusterAccess{Kubeconfig: h.adminKubecfg},
	})
	must(t, err, "build TenantK8sEvictor")
	counts, err := evictor.EvictTenantsFromClusters(ctx, []string{tenantID})
	must(t, err, "evict the tenant (list, delete, patch on every platform CR it owns)")
	// Tenant, LoopRuntimeApplication, Environment and ExposedRoute.
	if counts.MgmtCRsDeleted < 4 {
		t.Errorf("the eviction deleted %d platform CRs, want the 4 the tenant owns", counts.MgmtCRsDeleted)
	}
	if counts.FinalizersCleared < 4 {
		t.Errorf("the eviction cleared the finalizers of %d platform CRs, want the 4 the tenant owns", counts.FinalizersCleared)
	}
}

// denied checks the grants #1374 removed, with SubjectAccessReviews for the API identity.
func (h *harness) denied(ctx context.Context, t *testing.T) {
	for _, attr := range []authorizationv1.ResourceAttributes{
		{Namespace: "", Resource: "secrets", Verb: "list"},
		{Namespace: "argocd", Resource: "secrets", Verb: "get"},
		{Namespace: "kube-system", Resource: "secrets", Verb: "get"},
		{Namespace: controlPlaneNamespace, Resource: "secrets", Verb: "list"},
		{Namespace: controlPlaneNamespace, Resource: "secrets", Verb: "watch"},
		{Namespace: "", Resource: "configmaps", Verb: "list"},
		{Namespace: controlPlaneNamespace, Resource: "configmaps", Verb: "get"},
		{Namespace: controlPlaneNamespace, Group: apiv1.GroupVersion.Group, Resource: "platformbootstraps", Verb: "get"},
		{Namespace: controlPlaneNamespace, Group: apiv1.GroupVersion.Group, Resource: "clustercredentials", Verb: "get"},
		{Namespace: controlPlaneNamespace, Group: apiv1.GroupVersion.Group, Resource: "clustercredentials", Verb: "create"},
		{Namespace: controlPlaneNamespace, Group: apiv1.GroupVersion.Group, Resource: "tenants", Subresource: "status", Verb: "update"},
		{Namespace: "default", Group: apiv1.GroupVersion.Group, Resource: "tenants", Verb: "get"},
		{Namespace: "", Group: apiv1.GroupVersion.Group, Resource: "tenants", Verb: "list"},
	} {
		if h.can(ctx, t, attr) {
			t.Errorf("the API identity may %s %s/%s %q in namespace %q", attr.Verb, attr.Group, attr.Resource, attr.Subresource, attr.Namespace)
		}
	}
	// The named grant the token provider needs stays.
	if !h.can(ctx, t, authorizationv1.ResourceAttributes{Namespace: controlPlaneNamespace, Resource: "secrets", Verb: "get", Name: "argocd-refresh-credentials"}) {
		t.Error("the API identity may not read argocd-refresh-credentials, which the token provider needs")
	}
}

func (h *harness) can(ctx context.Context, t *testing.T, attr authorizationv1.ResourceAttributes) bool {
	t.Helper()
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User: apiUser, Groups: apiGroups, ResourceAttributes: &attr,
	}}
	if err := h.admin.Create(ctx, sar); err != nil {
		t.Fatalf("SubjectAccessReview %+v: %v", attr, err)
	}
	return sar.Status.Allowed
}

func (h *harness) create(ctx context.Context, t *testing.T, obj client.Object) {
	t.Helper()
	if err := h.admin.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

func (h *harness) apiDynamic(t *testing.T) dynamic.Interface {
	t.Helper()
	dyn, err := dynamic.NewForConfig(h.apiCfg)
	must(t, err, "API dynamic client")
	return dyn
}

// writeKubeconfig writes the envtest admin credentials, impersonating the API's
// ServiceAccount when asAPI is set: the constructors that take a kubeconfig path then run
// as the API, the way the in-cluster config runs them on core.
func writeKubeconfig(t *testing.T, path string, cfg *rest.Config, asAPI bool) string {
	t.Helper()
	auth := &clientcmdapi.AuthInfo{ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken}
	if asAPI {
		auth.Impersonate = apiUser
		auth.ImpersonateGroups = apiGroups
	}
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["envtest"] = auth
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "envtest"}
	kc.CurrentContext = "envtest"
	if err := clientcmd.WriteToFile(*kc, path); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

func workloadNamespace(t *testing.T) string {
	t.Helper()
	ref, err := domain.NewEnvRef(tenantID, project, env)
	must(t, err, "EnvRef")
	ns, err := ref.Namespace()
	must(t, err, "workload namespace")
	return ns
}

// externalSecretCRD is the shape of the ESO CRD the secret-sync broker writes on the cell.
func externalSecretCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "externalsecrets.external-secrets.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "external-secrets.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: "externalsecrets", Singular: "externalsecret", Kind: "ExternalSecret", ListKind: "ExternalSecretList",
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}

func repoPath(t *testing.T, elem ...string) string {
	t.Helper()
	wd, err := os.Getwd()
	must(t, err, "working directory")
	// api/internal/k8s/apirbac → repository root.
	return filepath.Join(append([]string{wd, "..", "..", "..", ".."}, elem...)...)
}

func run(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	var stderr strings.Builder
	cmd := exec.Command(name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, stderr.String())
	}
	return out
}

func must(t *testing.T, err error, what string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}
