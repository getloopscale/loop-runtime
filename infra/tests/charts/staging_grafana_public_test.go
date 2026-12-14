// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"
)

const stagingGrafanaHost = "grafana.staging.getloopscale.com"

// Staging's Grafana is served in the browser at its own host, through the edge and the
// core cluster's Traefik, and only behind its own login: no anonymous viewer, no sign-up,
// and an admin password from Secrets Manager rather than one the chart makes up at every
// install. The Prometheus it reads stays private: no route names the metrics store.
func TestStagingGrafanaAnswersOnItsHostOnlyAfterLogin(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "grafana", stagingOutputs...)

	if got := dig(values, "grafana.ini", "server", "root_url"); got != "https://"+stagingGrafanaHost+"/" {
		t.Errorf("grafana.ini server.root_url = %v, want https://%s/: links and redirects would point elsewhere", got, stagingGrafanaHost)
	}
	if got := dig(values, "grafana.ini", "auth.anonymous", "enabled"); got != false {
		t.Errorf("grafana.ini auth.anonymous.enabled = %v, want false", got)
	}
	if got := dig(values, "grafana.ini", "users", "allow_sign_up"); got != false {
		t.Errorf("grafana.ini users.allow_sign_up = %v, want false", got)
	}
	if got := dig(values, "grafana.ini", "security", "cookie_secure"); got != true {
		t.Errorf("grafana.ini security.cookie_secure = %v, want true: the host is HTTPS only", got)
	}
	if got := dig(values, "admin", "existingSecret"); got != "grafana-admin" {
		t.Errorf("admin.existingSecret = %v, want grafana-admin, written from Secrets Manager", got)
	}
	if got := dig(values, "admin", "userKey"); got != "admin-user" {
		t.Errorf("admin.userKey = %v, want admin-user: the login comes from the Secret", got)
	}
	// The chart's adminUser applies only without existingSecret; set here it would be a
	// login written in the repository.
	if got := dig(values, "adminUser"); got != nil {
		t.Errorf("adminUser = %v, want unset: the login comes from the Secret", got)
	}
	// Grafana logs a user in by email as well as by login, and its admin's default email
	// is admin@localhost: the email comes from the Secret too.
	if ref := dig(values, "envValueFrom", "GF_SECURITY_ADMIN_EMAIL", "secretKeyRef"); dig(ref, "name") != "grafana-admin" || dig(ref, "key") != "admin-email" {
		t.Errorf("envValueFrom.GF_SECURITY_ADMIN_EMAIL.secretKeyRef = %v, want admin-email of grafana-admin", ref)
	}
	if got := dig(values, "grafana.ini", "security", "admin_email"); got != nil {
		t.Errorf("grafana.ini security.admin_email = %v, want unset: the email comes from the Secret", got)
	}
	for _, key := range []string{"GF_SECURITY_ADMIN_USER", "GF_SECURITY_ADMIN_PASSWORD", "GF_SECURITY_ADMIN_EMAIL"} {
		if got := dig(values, "env", key); got != nil {
			t.Errorf("env.%s = %v, want unset: it would replace the Secret", key, got)
		}
	}

	// The Secret the admin login reads, from the platform secret through the cluster's store.
	var found bool
	objects, _ := dig(values, "extraObjects").([]any)
	for _, item := range objects {
		obj, _ := item.(map[string]any)
		if obj["kind"] != "ExternalSecret" || dig(obj, "metadata", "name") != "grafana-admin" {
			continue
		}
		found = true
		if ns := dig(obj, "metadata", "namespace"); ns != "monitoring" {
			t.Errorf("ExternalSecret grafana-admin namespace = %v, want monitoring", ns)
		}
		if store := dig(obj, "spec", "secretStoreRef", "name"); store != "aws-secrets-manager" {
			t.Errorf("ExternalSecret grafana-admin store = %v, want aws-secrets-manager", store)
		}
		// Both halves of the login come from the platform secret: the repository names
		// the keys, never the values.
		want := map[string]string{"admin-user": "grafana-admin-user", "admin-password": "grafana-admin-password", "admin-email": "grafana-admin-email"}
		data, _ := dig(obj, "spec", "data").([]any)
		got := map[string]string{}
		for _, d := range data {
			if dig(d, "remoteRef", "key") != "loop-runtime/staging/platform" {
				t.Errorf("ExternalSecret grafana-admin reads %v, want loop-runtime/staging/platform", dig(d, "remoteRef", "key"))
			}
			key, _ := dig(d, "secretKey").(string)
			prop, _ := dig(d, "remoteRef", "property").(string)
			got[key] = prop
		}
		if len(got) != len(want) || got["admin-user"] != want["admin-user"] || got["admin-password"] != want["admin-password"] || got["admin-email"] != want["admin-email"] {
			t.Errorf("ExternalSecret grafana-admin data = %v, want %v", got, want)
		}
		if tmpl := dig(obj, "spec", "target", "template"); tmpl != nil {
			t.Errorf("ExternalSecret grafana-admin has a template %v: a value written there would be a login in the repository", tmpl)
		}
	}
	if !found {
		t.Error("no ExternalSecret grafana-admin among Grafana's extraObjects")
	}
}

func TestGrafanaStaysOffTheInternetWhereNoHostIsNamed(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", "prod", "grafana", stagingOutputs...)
	if got := dig(values, "admin", "existingSecret"); got != nil && got != "" {
		t.Errorf("prod admin.existingSecret = %v, want the chart's own: prod names no Grafana host", got)
	}
	if got := dig(values, "grafana.ini", "auth.anonymous", "enabled"); got != false {
		t.Errorf("prod grafana.ini auth.anonymous.enabled = %v, want false", got)
	}
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "prod", "public-routes", "infra/helm/public-routes", helmfileCoreEnv...)
	if strings.Contains(out, "public-grafana") {
		t.Error("prod renders public-grafana with no Grafana host")
	}
}

func TestStagingRoutesTheGrafanaHostToGrafanaAndNothingToTheMetricsStore(t *testing.T) {
	out := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "public-routes", "infra/helm/public-routes", helmfileCoreEnv...)

	route := renderedObject(t, out, "IngressRoute", "public-grafana")
	if route == nil {
		t.Fatal("no IngressRoute named public-grafana rendered for staging")
	}
	if ns := dig(route, "metadata", "namespace"); ns != "monitoring" {
		t.Errorf("public-grafana namespace = %v, want monitoring, where the grafana Service is", ns)
	}
	routes, _ := dig(route, "spec", "routes").([]any)
	if len(routes) != 1 {
		t.Fatalf("public-grafana routes = %v, want one", routes)
	}
	match, _ := dig(routes[0], "match").(string)
	if !strings.Contains(match, "Host(`"+stagingGrafanaHost+"`)") {
		t.Errorf("match = %q, want the Grafana host", match)
	}
	// Grafana serves its own metrics at /metrics without a login.
	if !strings.Contains(match, "!PathPrefix(`/metrics`)") {
		t.Errorf("match = %q, want /metrics left out", match)
	}
	services, _ := dig(routes[0], "services").([]any)
	if len(services) != 1 || dig(services[0], "name") != "grafana" || dig(services[0], "port") != 3000 {
		t.Errorf("services = %v, want grafana:3000", services)
	}

	for _, obj := range renderedObjectsOfKind(t, out, "IngressRoute") {
		rs, _ := dig(obj, "spec", "routes").([]any)
		for _, r := range rs {
			svcs, _ := dig(r, "services").([]any)
			for _, s := range svcs {
				if dig(s, "name") == "metrics-store" || dig(s, "port") == 9090 {
					t.Errorf("IngressRoute %v routes to %v: the metrics store is private", dig(obj, "metadata", "name"), s)
				}
			}
		}
	}
}
