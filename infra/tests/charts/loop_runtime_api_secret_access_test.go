// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// What loop-runtime-api may do on the core cluster, locked on its one chart
// (charts/loop-runtime-api) in both of its installs: ArgoCD with the chart defaults, and the
// Helmfile bootstrap with values-bootstrap.yaml.
//
// Every Secret and platform CR the API reads or writes on core lives in the control-plane
// namespace, so the grant is a namespaced Role there and the ClusterRole carries none of it
// (#1374). The table below is the measured access of the API code; a rule the code does not
// need, or a CRD added to the chart without a code path behind it, fails the exact match.

// loopRuntimeAPIControlPlaneGrant is one verb on one resource (or on the named objects of
// one resource) in the API's control-plane Role.
type loopRuntimeAPIControlPlaneGrant struct {
	group, resource, verb string
	names                 string // one resourceName; "" is the whole resource
}

const platformGroup = "runtime.getloopscale.com"

// loopRuntimeAPIControlPlaneAccess is what the API calls on core, by resource:
//
//   - tenants: TenantCRManager (get, create, update, patch by server-side apply),
//     TenantCRCellPatcher (merge patch of spec.cellID), TenantK8sEvictor (list, delete,
//     patch of the finalizers).
//   - loopruntimeapplications: ApplicationCRManager (get, create, update) and the evictor.
//   - previewenvironments: PreviewCRManager (get, create, update, list, delete).
//   - environments: EnvironmentCRReader (get) and the evictor (list, delete, patch).
//   - exposedroutes: K8sEdgeRouteSource (list) and the evictor (list, delete, patch).
//   - clustercredentials: K8sCellStore (list).
//   - secrets: the ArgoCD token provider reads argocd-refresh-credentials and keeps its token
//     in loop-runtime-api-tokens (get, create, update); the secret-sync broker writes one Secret
//     per tenant secret under a generated name (get, create, update, delete), which is why
//     the last rule cannot name its objects.
var loopRuntimeAPIControlPlaneAccess = map[string][]string{
	"tenants":                 {"get", "list", "create", "update", "patch", "delete"},
	"loopruntimeapplications": {"get", "list", "create", "update", "patch", "delete"},
	"previewenvironments":     {"get", "list", "create", "update", "delete"},
	"environments":            {"get", "list", "patch", "delete"},
	"exposedroutes":           {"list", "patch", "delete"},
	"clustercredentials":      {"list"},
}

func wantLoopRuntimeAPIControlPlaneGrants() []loopRuntimeAPIControlPlaneGrant {
	var want []loopRuntimeAPIControlPlaneGrant
	for resource, verbs := range loopRuntimeAPIControlPlaneAccess {
		for _, v := range verbs {
			want = append(want, loopRuntimeAPIControlPlaneGrant{group: platformGroup, resource: resource, verb: v})
		}
	}
	want = append(want, []loopRuntimeAPIControlPlaneGrant{
		{group: "", resource: "secrets", verb: "get", names: "argocd-refresh-credentials"},
		{group: "", resource: "secrets", verb: "get", names: "loop-runtime-api-tokens"},
		{group: "", resource: "secrets", verb: "update", names: "loop-runtime-api-tokens"},
		{group: "", resource: "secrets", verb: "create"},
		{group: "", resource: "secrets", verb: "get"},
		{group: "", resource: "secrets", verb: "update"},
		{group: "", resource: "secrets", verb: "delete"},
	}...)
	sortGrants(want)
	return want
}

var loopRuntimeAPIInstalls = []struct {
	name   string
	values []string
}{
	{"ArgoCD install (chart defaults)", nil},
	{"Helmfile bootstrap install", []string{"values-bootstrap.yaml"}},
}

// loopRuntimeAPIControlPlaneNamespace is api/internal/k8s.ControlPlaneNamespace, where every
// platform CR and Secret the API touches on core lives.
const loopRuntimeAPIControlPlaneNamespace = "loop-runtime-system"

func loopRuntimeAPIRBAC(t *testing.T, values []string) renderedRBAC {
	t.Helper()
	chart := uniqueChart(t, "loop-runtime-api")
	files := make([]string, 0, len(values))
	for _, v := range values {
		files = append(files, filepath.Join(chart, v))
	}
	return renderRBAC(t, "loop-runtime-api", nil, files...)
}

// TestLoopRuntimeAPIClusterRoleGrantsNoSecretsConfigMapsOrPlatformCRs: a cluster-wide rule
// on Secrets lets the internet-facing API read every credential on core, cell kubeconfigs,
// Argo CD and identity provider secrets included, and a wildcard on runtime.getloopscale.com
// hands it ClusterCredentials and PlatformBootstraps in every namespace (#1374).
func TestLoopRuntimeAPIClusterRoleGrantsNoSecretsConfigMapsOrPlatformCRs(t *testing.T) {
	for _, install := range loopRuntimeAPIInstalls {
		t.Run(install.name, func(t *testing.T) {
			rbac := loopRuntimeAPIRBAC(t, install.values)
			if len(rbac.clusterRoles) == 0 {
				t.Fatal("loop-runtime-api rendered no ClusterRole")
			}
			for _, cr := range rbac.clusterRoles {
				for _, r := range cr.Rules {
					if grantsCoreResource(r, "secrets") || grantsCoreResource(r, "configmaps") {
						t.Errorf("ClusterRole %s grants %v on %v cluster-wide", cr.Name, r.Verbs, r.Resources)
					}
					if slices.Contains(r.APIGroups, platformGroup) || slices.Contains(r.APIGroups, "*") {
						t.Errorf("ClusterRole %s grants %v on %v in %v cluster-wide; platform CRs are granted in the control-plane namespace only",
							cr.Name, r.Verbs, r.Resources, r.APIGroups)
					}
				}
			}
			// The build pipeline's Workflows and tenant namespaces stay cluster-wide.
			var rules []rbacv1.PolicyRule
			for _, cr := range rbac.clusterRoles {
				rules = append(rules, cr.Rules...)
			}
			if !slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool { return slices.Contains(r.APIGroups, "argoproj.io") }) {
				t.Error("the argoproj.io grant is gone; the build pipeline's Workflows break")
			}
			if !slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool { return grantsCoreResource(r, "namespaces") }) {
				t.Error("the namespaces grant is gone; tenant provisioning breaks")
			}
		})
	}
}

// TestLoopRuntimeAPIControlPlaneRoleGrantsExactlyWhatTheCodeCalls pins the namespaced Role:
// in loop-runtime-system, where the API's code reads and writes (k8s.ControlPlaneNamespace),
// whatever namespace the release is in, bound to the ServiceAccount, with the verbs of the
// table above and nothing else, in both installs. The test renders the release in helm's
// default namespace, so a Role that follows the release namespace fails here.
func TestLoopRuntimeAPIControlPlaneRoleGrantsExactlyWhatTheCodeCalls(t *testing.T) {
	want := wantLoopRuntimeAPIControlPlaneGrants()
	for _, install := range loopRuntimeAPIInstalls {
		t.Run(install.name, func(t *testing.T) {
			rbac := loopRuntimeAPIRBAC(t, install.values)
			if saNamespace := loopRuntimeAPIServiceAccountNamespace(t, rbac); saNamespace == loopRuntimeAPIControlPlaneNamespace {
				t.Fatalf("the release rendered in %q; render it elsewhere so the Role's namespace is tested", saNamespace)
			}
			var got []loopRuntimeAPIControlPlaneGrant
			for _, role := range rbac.roles {
				if role.Namespace != loopRuntimeAPIControlPlaneNamespace {
					t.Errorf("Role %s is in namespace %q, want the control-plane namespace %q", role.Name, role.Namespace, loopRuntimeAPIControlPlaneNamespace)
				}
				if !rbac.boundToOperator(role) {
					t.Errorf("Role %s/%s is not bound to ServiceAccount %s", role.Namespace, role.Name, rbac.serviceAccount)
				}
				got = append(got, grantsOf(role.Rules)...)
			}
			sortGrants(got)
			got = slices.Compact(got)
			if !slices.Equal(got, want) {
				t.Errorf("control-plane Role grants\n  %v\nwant\n  %v", got, want)
			}
		})
	}
}

// TestLoopRuntimeAPIGrantsOnlyPlatformCRDsTheChartInstalls: a misspelt plural in the Role
// grants nothing and leaves the code path it was meant for answering Forbidden.
func TestLoopRuntimeAPIGrantsOnlyPlatformCRDsTheChartInstalls(t *testing.T) {
	crds := uniqueChart(t, "loop-runtime-crds")
	for resource := range loopRuntimeAPIControlPlaneAccess {
		if _, err := os.Stat(filepath.Join(crds, "templates", resource+".yaml")); err != nil {
			t.Errorf("the API is granted %s.%s, which charts/loop-runtime-crds does not install: %v", resource, platformGroup, err)
		}
	}
}

// TestLoopRuntimeAPIRefusesTheRemovedRBACSwitches: rbac.legacyClusterWideSecrets and
// rbac.controlPlaneSecrets are gone (#1374). An install that still sets either fails at the
// schema, instead of rendering without the grant it believes it asked for.
func TestLoopRuntimeAPIRefusesTheRemovedRBACSwitches(t *testing.T) {
	chart := uniqueChart(t, "loop-runtime-api")
	for _, key := range []string{"rbac.legacyClusterWideSecrets", "rbac.controlPlaneSecrets"} {
		t.Run(key, func(t *testing.T) {
			if _, err := renderChartE(t, chart, "loop-runtime-api", map[string]string{key: "true"}); err == nil {
				t.Errorf("helm rendered with %s set; the values schema must refuse the removed key", key)
			}
		})
	}
}

func loopRuntimeAPIServiceAccountNamespace(t *testing.T, rbac renderedRBAC) string {
	t.Helper()
	for _, rb := range rbac.roleBindings {
		for _, s := range rb.Subjects {
			if s.Kind == rbacv1.ServiceAccountKind && s.Name == rbac.serviceAccount {
				return s.Namespace
			}
		}
	}
	t.Fatal("no RoleBinding binds the loop-runtime-api ServiceAccount")
	return ""
}

func grantsOf(rules []rbacv1.PolicyRule) []loopRuntimeAPIControlPlaneGrant {
	var out []loopRuntimeAPIControlPlaneGrant
	for _, r := range rules {
		names := slices.Clone(r.ResourceNames)
		sort.Strings(names)
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					if len(names) == 0 {
						out = append(out, loopRuntimeAPIControlPlaneGrant{group: g, resource: res, verb: v})
						continue
					}
					for _, n := range names {
						out = append(out, loopRuntimeAPIControlPlaneGrant{group: g, resource: res, verb: v, names: n})
					}
				}
			}
		}
	}
	return out
}

func sortGrants(gs []loopRuntimeAPIControlPlaneGrant) {
	slices.SortFunc(gs, func(a, b loopRuntimeAPIControlPlaneGrant) int {
		return strings.Compare(a.group+"/"+a.resource+"/"+a.verb+"/"+a.names, b.group+"/"+b.resource+"/"+b.verb+"/"+b.names)
	})
}

func TestLoopRuntimeAPIProjectsTheOpenBaoTokenOnlyWhenVaultIsEnabled(t *testing.T) {
	chart := uniqueChart(t, "loop-runtime-api")
	bootstrap := filepath.Join(chart, "values-bootstrap.yaml")
	on := map[string]string{"vault.enabled": "true"}

	for _, tc := range []struct {
		name   string
		set    map[string]string
		values []string
		want   bool
	}{
		{"ArgoCD install, vault on", on, nil, true},
		{"ArgoCD install, vault off (default)", nil, nil, false},
		{"bootstrap install, vault on", on, []string{bootstrap}, true},
		{"bootstrap install, vault off (default)", nil, []string{bootstrap}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deploy := loopRuntimeAPIDeployment(t, chart, tc.set, tc.values)
			token, mounted := vaultTokenProjection(deploy)
			if !tc.want {
				if token != nil || mounted != "" {
					t.Errorf("vault-sa-token is rendered while vault is off")
				}
				return
			}
			if token == nil {
				t.Fatal("no vault-sa-token projected volume while vault.enabled=true")
			}
			if token.Audience != "vault.runtime.getloopscale.com" {
				t.Errorf("token audience = %q, want vault.runtime.getloopscale.com", token.Audience)
			}
			if token.ExpirationSeconds == nil || *token.ExpirationSeconds != 3600 {
				t.Errorf("token expirationSeconds = %v, want 3600", token.ExpirationSeconds)
			}
			if mounted != "/var/run/secrets/vault.runtime.getloopscale.com" {
				t.Errorf("vault-sa-token mounted at %q, want /var/run/secrets/vault.runtime.getloopscale.com", mounted)
			}
		})
	}
}

func loopRuntimeAPIDeployment(t *testing.T, chart string, set map[string]string, values []string) appsv1.Deployment {
	t.Helper()
	var deploy appsv1.Deployment
	out := renderChart(t, chart, "loop-runtime-api", set, values...)
	docs := chartrender.SplitYAMLByKind(out, "Deployment")
	if len(docs) != 1 {
		t.Fatalf("loop-runtime-api rendered %d Deployments, want 1", len(docs))
	}
	if err := yaml.Unmarshal([]byte(docs[0]), &deploy); err != nil {
		t.Fatalf("decode the loop-runtime-api Deployment: %v", err)
	}
	return deploy
}

// vaultTokenProjection returns the ServiceAccount token source of the vault-sa-token
// volume and where a container mounts it; nil and "" when it is not rendered.
func vaultTokenProjection(deploy appsv1.Deployment) (*corev1.ServiceAccountTokenProjection, string) {
	var token *corev1.ServiceAccountTokenProjection
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name != "vault-sa-token" || v.Projected == nil {
			continue
		}
		for _, s := range v.Projected.Sources {
			if s.ServiceAccountToken != nil {
				token = s.ServiceAccountToken
			}
		}
	}
	for _, c := range deploy.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == "vault-sa-token" {
				return token, m.MountPath
			}
		}
	}
	return token, ""
}
