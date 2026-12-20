// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"testing"
)

// Staging and preprod turn on loop-runtime-api's admin routes, so the validation run can pin
// one tenant on every cell and deploy there (#1002). The operator secret those routes check
// comes from the platform secret through External Secrets, never from a value in Helm.

// adminAPIEnvironments are the environments whose validation pins a tenant on each cell, with
// the infra-live outputs their sync exports.
var adminAPIEnvironments = map[string][]string{
	"staging": stagingOutputs,
	"preprod": preprodOutputs,
}

func TestStagingAndPreprodAPIServeTheAdminRoutes(t *testing.T) {
	for env, outputs := range adminAPIEnvironments {
		t.Run(env, func(t *testing.T) {
			rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "loop-runtime-api", "charts/loop-runtime-api", outputs...)
			config := renderedObject(t, rendered, "ConfigMap", "loop-runtime-api")
			if config == nil {
				t.Fatal("no ConfigMap loop-runtime-api")
			}
			if got := dig(config, "data", "LOOP_RUNTIME_ADMIN_API"); got != "true" {
				t.Errorf("LOOP_RUNTIME_ADMIN_API = %v, want \"true\": the pin route answers 404 without it", got)
			}

			// The secret reaches the container from the Secret External Secrets writes...
			deploy := renderedObject(t, rendered, "Deployment", "loop-runtime-api")
			if deploy == nil {
				t.Fatal("no Deployment loop-runtime-api")
			}
			if !mountsSecret(deploy, "loop-runtime-api-admin") {
				t.Error("the api container does not read the Secret loop-runtime-api-admin")
			}
			// ...and never from the chart's own Secret, which Helm values fill.
			if own := renderedObject(t, rendered, "Secret", "loop-runtime-api"); own != nil {
				for _, section := range []string{"data", "stringData"} {
					if v := dig(own, section, "LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET"); v != nil {
						t.Errorf("the chart's Secret carries LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET in %s: it must come from the platform secret", section)
					}
				}
			}
		})
	}
}

func TestStagingAndPreprodAdminSecretComesFromThePlatformSecret(t *testing.T) {
	for env, outputs := range adminAPIEnvironments {
		t.Run(env, func(t *testing.T) {
			rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "aws-secrets-manager", "infra/helm/aws-secrets-manager", outputs...)
			es := renderedObject(t, rendered, "ExternalSecret", "loop-runtime-api-admin")
			if es == nil {
				t.Fatal("no ExternalSecret loop-runtime-api-admin")
			}
			if ns := dig(es, "metadata", "namespace"); ns != "loop-runtime-system" {
				t.Errorf("loop-runtime-api-admin is in namespace %v, want loop-runtime-system", ns)
			}
			if got := dig(es, "spec", "target", "name"); got != "loop-runtime-api-admin" {
				t.Errorf("loop-runtime-api-admin writes Secret %v", got)
			}
			want := map[string]string{
				"LOOP_RUNTIME_ADMIN_SERVICE_AUTH_SECRET": "loop-runtime/" + env + "/platform#api-admin-service-auth-secret",
			}
			refs := externalSecretRefs(t, es)
			if len(refs) != len(want) {
				t.Errorf("loop-runtime-api-admin maps %v, want exactly %v", refs, want)
			}
			for key, ref := range want {
				if refs[key] != ref {
					t.Errorf("%s reads %q, want %q", key, refs[key], ref)
				}
			}
		})
	}
}

// mountsSecret reports whether a container of the Deployment reads every key of the named
// Secret through envFrom.
func mountsSecret(deploy map[string]any, name string) bool {
	containers, _ := dig(deploy, "spec", "template", "spec", "containers").([]any)
	for _, c := range containers {
		sources, _ := dig(c, "envFrom").([]any)
		for _, s := range sources {
			if dig(s, "secretRef", "name") == name {
				return true
			}
		}
	}
	return false
}
