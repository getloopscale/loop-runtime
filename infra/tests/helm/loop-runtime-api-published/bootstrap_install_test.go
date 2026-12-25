//go:build helm_render

package loopruntimeapipublished_test

// The Helmfile bootstrap installs this chart with charts/loop-runtime-api/values-bootstrap.yaml.
// These tests render THAT install and assert what the deleted bootstrap chart
// (infra/helm/loop-runtime-api) used to guarantee, now expressed through typed values.

import (
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
	"github.com/stretchr/testify/require"
	appsV1 "k8s.io/api/apps/v1"
	coreV1 "k8s.io/api/core/v1"
	rbacV1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const bootstrapValues = "charts/loop-runtime-api/values-bootstrap.yaml"

// renderInstall renders the whole chart with the given values file ("" for the
// published defaults) and optional --set overrides layered on top.
func renderInstall(t *testing.T, valuesFile string, set map[string]string) string {
	t.Helper()
	chartPath, err := chartrender.PublishedChartPath(chartName)
	require.NoError(t, err)
	opts, err := chartrender.NewOptions(chartPath, valuesFile)
	require.NoError(t, err)
	opts.SetValues = set
	return chartrender.RenderTemplate(t, opts, chartPath, "loop-runtime-api", nil)
}

func renderBootstrap(t *testing.T, set map[string]string) string {
	t.Helper()
	return renderInstall(t, bootstrapValues, set)
}

func apiContainer(t *testing.T, out string) (appsV1.Deployment, coreV1.Container) {
	t.Helper()
	var d appsV1.Deployment
	chartrender.MustUnmarshalK8SYamlByKind(t, out, "Deployment", &d)
	require.NotEmpty(t, d.Spec.Template.Spec.Containers)
	return d, d.Spec.Template.Spec.Containers[0]
}

func envVar(t *testing.T, c coreV1.Container, name string) coreV1.EnvVar {
	t.Helper()
	for _, e := range c.Env {
		if e.Name == name {
			return e
		}
	}
	t.Fatalf("container %q declares no variable %s", c.Name, name)
	return coreV1.EnvVar{}
}

func secretSource(t *testing.T, c coreV1.Container, name string) coreV1.EnvFromSource {
	t.Helper()
	for _, s := range c.EnvFrom {
		if s.SecretRef != nil && s.SecretRef.Name == name {
			return s
		}
	}
	t.Fatalf("container %q mounts no Secret %s through envFrom", c.Name, name)
	return coreV1.EnvFromSource{}
}

func TestAPIBootstrapInstall_PullsTheCISentinelFromTheRegistry(t *testing.T) {
	t.Parallel()
	_, c := apiContainer(t, renderBootstrap(t, nil))
	require.Equal(t, "registry.digitalocean.com/loop-runtime-system/loopruntime-api:SET-BY-CI", c.Image,
		"a forgotten tag override must fail with ImagePullBackOff naming SET-BY-CI (issue #232)")
}

func TestAPIBootstrapInstall_RequiresTheDatabaseCredentialsSecret(t *testing.T) {
	t.Parallel()
	_, c := apiContainer(t, renderBootstrap(t, nil))
	src := secretSource(t, c, "loop-runtime-db-credentials")
	require.NotNil(t, src.SecretRef.Optional)
	require.False(t, *src.SecretRef.Optional,
		"an API up without a database answers 200 on the shallow probe with 27 of 36 surfaces off (B-116)")
	ref := envVar(t, c, "DATABASE_URL").ValueFrom.SecretKeyRef
	require.NotNil(t, ref, "DATABASE_URL must come from a Secret key")
	require.Equal(t, "loop-runtime-db-credentials", ref.Name)
	require.Equal(t, "api-uri", ref.Key,
		"the request pool connects as the non-owner loop_runtime_api role, stored under `api-uri`; `uri` is the owner's (#396)")
}

func TestAPIBootstrapInstall_TakesTheAppRoleSecretIDOnlyFromAnOptionalSecret(t *testing.T) {
	t.Parallel()
	_, c := apiContainer(t, renderBootstrap(t, nil))
	src := secretSource(t, c, "loop-runtime-openbao-approle")
	require.NotNil(t, src.SecretRef.Optional)
	require.True(t, *src.SecretRef.Optional, "installs without OpenBao boot without it")
	for _, e := range c.Env {
		require.NotEqual(t, "OPENBAO_VAULT_SECRET_ID", e.Name,
			"the secret_id must never be an inline variable (plan 2026-06-10-j22-openbao-transit-eso-sync T6.1)")
	}
}

func TestAPIBootstrapInstall_TakesTheGitOpsTokensFromTheirSecrets(t *testing.T) {
	t.Parallel()
	_, c := apiContainer(t, renderBootstrap(t, nil))
	for name, want := range map[string][2]string{
		"GITEA_TOKEN":  {"gitea-admin", "token"},                    // B78
		"ARGOCD_TOKEN": {"loop-runtime-api-tokens", "argocd-token"}, // F-12
	} {
		ref := envVar(t, c, name).ValueFrom.SecretKeyRef
		require.NotNil(t, ref, "%s must come from a Secret key", name)
		require.Equal(t, want[0], ref.Name, name)
		require.Equal(t, want[1], ref.Key, name)
	}
}

func TestAPIBootstrapInstall_MountsTheClusterKubeconfigsAndPointsTheBinaryAtThem(t *testing.T) {
	t.Parallel()
	d, c := apiContainer(t, renderBootstrap(t, nil))
	var vol *coreV1.Volume
	for i := range d.Spec.Template.Spec.Volumes {
		if d.Spec.Template.Spec.Volumes[i].Name == "cluster-kubeconfigs" {
			vol = &d.Spec.Template.Spec.Volumes[i]
		}
	}
	require.NotNil(t, vol, "the bootstrap install reaches the build and cell clusters through these kubeconfigs (B36)")
	require.NotNil(t, vol.Secret)
	require.Equal(t, "loop-runtime-cluster-kubeconfigs", vol.Secret.SecretName)
	require.NotNil(t, vol.Secret.Optional)
	require.True(t, *vol.Secret.Optional, "the Secret is generated after the chart is installed")
	for name, file := range map[string]string{
		"CORE_KUBECONFIG":   "core.kubeconfig",
		"BUILD_KUBECONFIG":  "build.kubeconfig",
		"CELL_0_KUBECONFIG": "cell-0.kubeconfig",
	} {
		require.Equal(t, "/etc/loop-runtime/kubeconfigs/"+file, envVar(t, c, name).Value, name)
	}
}

func TestAPIBootstrapInstall_PodsKeepTheLegacyAppLabelOutsideTheSelector(t *testing.T) {
	t.Parallel()
	d, _ := apiContainer(t, renderBootstrap(t, nil))
	require.Equal(t, "loop-runtime-api", d.Spec.Template.Labels["app"],
		"`-l app=loop-runtime-api` selectors in network policies, monitoring, scripts and tests must keep matching")
	_, inSelector := d.Spec.Selector.MatchLabels["app"]
	require.False(t, inSelector, "the selector is the chart's app.kubernetes.io pair; `app` is an extra pod label only")
}

func TestAPIBootstrapInstall_MountsAWritableTmpForTheGitOpsPusher(t *testing.T) {
	t.Parallel()
	_, c := apiContainer(t, renderBootstrap(t, nil))
	found := false
	for _, m := range c.VolumeMounts {
		if m.MountPath == "/tmp" {
			found = true
		}
	}
	require.True(t, found, "the root filesystem is read-only and the pusher clones under /tmp (B79)")
}

func TestAPIBootstrapInstall_RoutesTheAPIHostThroughTheEdgeLimitsWithACertificate(t *testing.T) {
	t.Parallel()
	out := renderBootstrap(t, nil)
	routes := chartrender.SplitYAMLByKind(out, "IngressRoute")
	require.Len(t, routes, 1)
	require.Contains(t, routes[0], "Host(`api.dev.getloopscale.com`)")
	var route struct {
		Spec struct {
			Routes []struct {
				Match       string `json:"match"`
				Middlewares []struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"middlewares"`
			} `json:"routes"`
			TLS struct {
				SecretName string `json:"secretName"`
			} `json:"tls"`
		} `json:"spec"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(routes[0]), &route))
	// The stream route comes first and leaves out body-limit: Traefik's buffering would hold
	// an open Server-Sent Events response until it ends (loop-runtime-common's ingressRoute).
	require.Len(t, route.Spec.Routes, 2, "a route for the streams, then one for everything else")
	middlewares := func(i int) []string {
		var names []string
		for _, m := range route.Spec.Routes[i].Middlewares {
			names = append(names, m.Namespace+"/"+m.Name)
		}
		return names
	}
	require.Contains(t, route.Spec.Routes[0].Match, "PathRegexp(`/(stream|timeline)$`)")
	require.ElementsMatch(t, []string{"traefik/rate-limit"}, middlewares(0),
		"a stream is rate limited and never buffered")
	require.ElementsMatch(t, []string{"traefik/rate-limit", "traefik/body-limit"}, middlewares(1),
		"the edge is the single instance of the rate limit and the body bound (SD-04.6, SD-14.1)")
	require.NotEmpty(t, route.Spec.TLS.SecretName, "TLS terminates at Traefik with the cert-manager certificate")
	certs := chartrender.SplitYAMLByKind(out, "Certificate")
	require.Len(t, certs, 1)
	require.Contains(t, certs[0], "letsencrypt-prod")
}

func TestAPIBootstrapInstall_PinsTheNodePortTheServerlbPublishes(t *testing.T) {
	t.Parallel()
	out := renderBootstrap(t, map[string]string{"service.type": "NodePort", "service.nodePort": "30001"})
	var svc coreV1.Service
	chartrender.MustUnmarshalK8SYamlByKind(t, out, "Service", &svc)
	require.Equal(t, coreV1.ServiceTypeNodePort, svc.Spec.Type)
	require.Equal(t, int32(30001), svc.Spec.Ports[0].NodePort, "k3d maps 30001 to host port 13001 (F-01)")
}

// The Applications grant the bootstrap install needs beyond the published RBAC is behind a
// value that defaults off, so an ArgoCD install keeps the narrower grant. The control-plane
// Role is in both installs: the API's Secret and platform CR calls need it everywhere, and
// infra/tests/charts pins its rules (#1374).
func TestAPIInstall_ApplicationsGrantIsOffByDefaultAndTheControlPlaneRoleIsAlwaysOn(t *testing.T) {
	t.Parallel()
	hasApplications := func(out string) bool {
		var role rbacV1.ClusterRole
		chartrender.MustUnmarshalK8SYamlByKind(t, out, "ClusterRole", &role)
		for _, r := range role.Rules {
			for _, res := range r.Resources {
				if res == "applications" {
					return true
				}
			}
		}
		return false
	}
	controlPlaneRole := func(out string) rbacV1.Role {
		roles := chartrender.SplitYAMLByKind(out, "Role")
		require.Len(t, roles, 1)
		var role rbacV1.Role
		require.NoError(t, yaml.Unmarshal([]byte(roles[0]), &role))
		return role
	}

	published := renderInstall(t, "", nil)
	require.False(t, hasApplications(published), "rbac.argocdApplications must default off")
	bootstrap := renderBootstrap(t, nil)
	require.True(t, hasApplications(bootstrap), "the bootstrap API patches and deletes ArgoCD Applications")

	for name, out := range map[string]string{"published": published, "bootstrap": bootstrap} {
		role := controlPlaneRole(out)
		for _, r := range role.Rules {
			for _, res := range r.Resources {
				if res == "secrets" {
					require.NotContains(t, r.Verbs, "list", "%s: the namespaced grant names what it needs, not a listing", name)
					require.NotContains(t, r.Verbs, "watch", "%s: the namespaced grant names what it needs, not a listing", name)
				}
			}
		}
	}
}

// `optional: true` is what lets a dependency vanish without startup saying anything
// (B-104: six of ten envFrom sources were absent in dev-public while the API
// served). The bootstrap chart asserted a comment above each one by scanning its
// template text; the schema now refuses an optional source, key or kubeconfig
// Secret that carries no reason, so an undecided exemption cannot render at all.
func TestAPIInstall_RefusesAnOptionalSecretWithoutAReason(t *testing.T) {
	t.Parallel()
	chartPath, err := chartrender.PublishedChartPath(chartName)
	require.NoError(t, err)
	for name, set := range map[string]map[string]string{
		"envFrom source": {
			"secrets.additionalSources[0].name":     "some-secret",
			"secrets.additionalSources[0].optional": "true",
		},
		"secret key": {
			"secrets.keyRefs[0].name":       "SOME_VAR",
			"secrets.keyRefs[0].secretName": "some-secret",
			"secrets.keyRefs[0].key":        "value",
			"secrets.keyRefs[0].optional":   "true",
		},
		"kubeconfig Secret": {
			"kubeconfig.clusterSecret.name":     "some-secret",
			"kubeconfig.clusterSecret.optional": "true",
		},
	} {
		t.Run(name, func(t *testing.T) {
			opts, err := chartrender.NewOptions(chartPath, "")
			require.NoError(t, err)
			opts.SetValues = set
			_, err = chartrender.RenderTemplateE(t, opts, chartPath, "loop-runtime-api", nil)
			require.Error(t, err, "an optional Secret must carry a reason (B-104)")
			require.Contains(t, err.Error(), "reason", "the refusal must name the missing field")
		})
	}
}
