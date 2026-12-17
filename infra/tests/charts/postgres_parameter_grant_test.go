// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// loopdatabases marks a database over its size cap read only and says why in
// loopscale.read_only_reason, a parameter its provisioner may SET only once the cluster grants
// it (getloopscale/loop-databases#18). CloudNativePG has no parameter grant, so the cluster's
// chart declares one PostgresParameterGrant per grant and the platform operator keeps it.
func TestTenantClusterDeclaresTheReadOnlyReasonGrant(t *testing.T) {
	for env, outputs := range map[string][]string{"staging": helmfileCoreEnv, "preprod": preprodOutputs} {
		t.Run(env, func(t *testing.T) {
			rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", env, "tenant-postgres-1",
				"infra/helm/platform-postgres", outputs...)
			var found map[string]any
			for _, g := range renderedObjectsOfKind(t, rendered, "PostgresParameterGrant") {
				if dig(g, "spec", "parameter") == "loopscale.read_only_reason" {
					found = g
				}
			}
			if found == nil {
				t.Fatal("tenant-postgres-1 declares no PostgresParameterGrant for loopscale.read_only_reason")
			}
			if got := dig(found, "spec", "role"); got != "loopdatabases_provisioner" {
				t.Errorf("the grant goes to %v, want loopdatabases_provisioner", got)
			}
			if got := dig(found, "spec", "cluster"); got != "tenant-postgres-1" {
				t.Errorf("the grant is on cluster %v, want tenant-postgres-1", got)
			}
			if got := dig(found, "metadata", "namespace"); got != nil && got != "loop-runtime-tenant-databases" {
				t.Errorf("the grant lives in %v, want the cluster's namespace", got)
			}
		})
	}
}

// The grant runs under the cluster's exec account, which the chart creates with restores.
// Without it the operator's Job would have no account to run as.
func TestParameterGrantsNeedTheClustersExecAccount(t *testing.T) {
	f := filepath.Join(t.TempDir(), "values.yaml")
	values := platformPostgresBase + `
parameterGrants:
  - parameter: loopscale.read_only_reason
    role: loopdatabases_provisioner
databaseRestore:
  enabled: false
`
	if err := os.WriteFile(f, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := renderChartE(t, uniqueChart(t, "platform-postgres"), "tenant-postgres-1", nil, f)
	if err == nil || !strings.Contains(err.Error(), "databaseRestore.enabled") {
		t.Errorf("render = %v, want a refusal naming databaseRestore.enabled", err)
	}
}

// The platform operator watches the grants and runs their Jobs, and still never execs.
func TestThePlatformOperatorMayKeepParameterGrants(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "loop-runtime-platform-operator",
		"charts/loop-runtime-platform-operator", stagingOutputs...)
	role := renderedObject(t, rendered, "Role", "loop-runtime-platform-operator-database-restore")
	if role == nil {
		t.Fatal("the platform operator gets no Role in the tenant namespace")
	}
	rules := roleRules(t, role)
	for key, verbs := range map[string][]string{
		"runtime.getloopscale.com/postgresparametergrants":        {"get", "list", "watch"},
		"runtime.getloopscale.com/postgresparametergrants/status": {"patch"},
		"batch/jobs": {"create", "delete"},
	} {
		for _, v := range verbs {
			if !slices.Contains(rules[key], v) {
				t.Errorf("the platform operator may not %s %s: %v", v, key, rules[key])
			}
		}
	}
	if _, ok := rules["/pods/exec"]; ok {
		t.Errorf("the platform operator may exec into the database pods: %v", rules)
	}
}

func TestTheCRDsChartInstallsPostgresParameterGrant(t *testing.T) {
	rendered := renderChart(t, filepath.Join(repoRoot(t), "charts", "loop-runtime-crds"), "loop-runtime-crds", nil)
	if renderedObject(t, rendered, "CustomResourceDefinition", "postgresparametergrants.runtime.getloopscale.com") == nil {
		t.Error("loop-runtime-crds does not install postgresparametergrants.runtime.getloopscale.com")
	}
}
