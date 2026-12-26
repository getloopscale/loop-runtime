// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"strings"
	"testing"

	"github.com/gruntwork-io/terratest/modules/k8s"
	"sigs.k8s.io/yaml"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// Every RoleBinding and ClusterRoleBinding of the admission-policies chart binds a
// ServiceAccount the chart itself creates: a binding to an account no cell has grants nothing
// and leaves its role without the identity it was written for (#1622). The chart is rendered
// with its defaults, as a cell installs it, and with every optional part on.
func TestAdmissionPoliciesChart_EveryBindingNamesAServiceAccountItCreates(t *testing.T) {
	chart := publishedChart(t, "loop-runtime-admission-policies")
	everything := cellDeliveryAgentValues()
	for k, v := range map[string]string{
		"cellBarrier.enabled":                              "true",
		"cellBarrier.image.tag":                            "test",
		"tenantImagePolicy.enabled":                        "true",
		"tenantImagePolicy.imageGlobs[0]":                  "registry.example/tenants/**",
		"tenantImagePolicy.publicKeySecret":                "tenant-signing",
		"tenantImagePolicy.registryToken.enabled":          "true",
		"tenantImagePolicy.registryToken.roleArn":          "arn:aws:iam::000000000000:role/minter",
		"tenantImagePolicy.registryToken.region":           "us-east-1",
		"tenantImagePolicy.registryToken.image.tag":        "test",
		"tenantImagePolicy.registryToken.repositoryPrefix": "tenants",
	} {
		everything[k] = v
	}
	for name, set := range map[string]map[string]string{"defaults": nil, "every optional part": everything} {
		t.Run(name, func(t *testing.T) {
			type subject struct{ Kind, Name, Namespace string }
			type object struct {
				Kind     string
				Metadata struct{ Name, Namespace string }
				Subjects []subject
			}
			var objects []object
			// The cell helmfile installs the chart in cosign-system, and the barrier refuses a
			// release that keeps its revisions in default.
			opts := renderOptions(t, chart, set, nil)
			opts.KubectlOptions = k8s.NewKubectlOptions("", "", "cosign-system")
			rendered := chartrender.RenderTemplate(t, opts, chart, "admission-policies", nil)
			for _, doc := range strings.Split(rendered, "\n---") {
				var o object
				if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
					t.Fatalf("decode a rendered document: %v", err)
				}
				objects = append(objects, o)
			}
			created := map[string]bool{}
			for _, o := range objects {
				if o.Kind == "ServiceAccount" {
					created[o.Metadata.Namespace+"/"+o.Metadata.Name] = true
				}
			}
			bindings := 0
			for _, o := range objects {
				if o.Kind != "RoleBinding" && o.Kind != "ClusterRoleBinding" {
					continue
				}
				bindings++
				for _, s := range o.Subjects {
					if s.Kind != "ServiceAccount" {
						t.Errorf("%s %s binds the %s %s; the chart binds only its ServiceAccounts", o.Kind, o.Metadata.Name, s.Kind, s.Name)
						continue
					}
					if !created[s.Namespace+"/"+s.Name] {
						t.Errorf("%s %s binds the ServiceAccount %s/%s, which the chart does not create", o.Kind, o.Metadata.Name, s.Namespace, s.Name)
					}
				}
			}
			if bindings == 0 {
				t.Fatal("the chart rendered no binding")
			}
		})
	}
}
