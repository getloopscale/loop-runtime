// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// The PriorityClasses Kubernetes defines on every cluster.
var builtinPriorityClasses = map[string]int64{
	"system-cluster-critical": 2000000000,
	"system-node-critical":    2000001000,
}

// The charts of our private registry, which a pull request cannot pull and so this test cannot
// render, by the value that sets the PriorityClass of every pod they render. The chart's own
// repository checks that the value reaches each pod: loop-sandbox's scripts/chart-check.sh for
// LoopSandbox (getloopscale/loop-sandbox#105). Here the release must pass a class above the
// tenants' through it.
var privateChartPriorityClassValue = map[string]string{
	"loopsandbox/loopsandbox": "priorityClassName",
}

// Tenant app pods run at the class of their tenant's plan, and the paid classes preempt lower
// priority pods (#682). A platform pod at priority 0 was preempted by tenant pods on a full
// cell: argo-rollouts went Pending and no release on that cell activated (#893). So every pod a
// cell release renders runs at a class above every tenant class, and no tenant pod can evict it.
//
// The releases are read from the helmfile, so a release added there is checked without a change
// here. Remote charts are rendered at their pinned versions, which needs the network.
func TestTenantPodsCannotPreemptAnyPlatformPodOnACell(t *testing.T) {
	var highestTenant int64
	for _, class := range apiv1.TenantPriorityClasses() {
		highestTenant = max(highestTenant, int64(class.Value))
	}
	if highestTenant == 0 {
		t.Fatal("apiv1 lists no tenant PriorityClass")
	}
	const helmfile = "cell.helmfile.yaml.gotmpl"
	for env, outputs := range map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs} {
		for _, cell := range []string{"cell-0", "cell-1"} {
			extraEnv := append(slices.Concat(helmfileBuildEnv, outputs), "LOOP_RUNTIME_CELL_CONTEXT="+cell)
			repos := upstreamRepositories(t, helmfile, env, extraEnv)
			rendered := map[string]string{}
			private := map[string]string{} // release name to the value that names its class
			for _, r := range listReleases(t, helmfile, env, extraEnv) {
				if !r.Installed {
					continue
				}
				if !isLocalChart(r.Chart) && strings.HasPrefix(repos[strings.SplitN(r.Chart, "/", 2)[0]].URL, ourChartRegistry) {
					key, known := privateChartPriorityClassValue[r.Chart]
					if !known {
						t.Errorf("%s %s: %s installs %s from our private registry, which this test cannot render: name the value that sets its pods' PriorityClass in privateChartPriorityClassValue", env, cell, r.Name, r.Chart)
					}
					private[r.Name] = key
					continue
				}
				if isLocalChart(r.Chart) && len(remoteDependencies(t, localChartDir(t, r.Chart))) == 0 {
					local, err := filepath.Rel(repoRoot(t), localChartDir(t, r.Chart))
					if err != nil {
						t.Fatal(err)
					}
					rendered[r.Name] = helmfileTemplate(t, helmfile, env, r.Name, local, extraEnv...)
				} else {
					rendered[r.Name] = renderThirdPartyRelease(t, helmfile, env, r.Name, extraEnv...)
				}
			}

			classes := map[string]int64{}
			for name, value := range builtinPriorityClasses {
				classes[name] = value
			}
			for _, out := range rendered {
				for _, pc := range renderedObjectsOfKind(t, out, "PriorityClass") {
					// The API server reads value as an int32: Helm's 1e+06 for a large number
					// in a values file is refused, and the class never exists.
					value, ok := dig(pc, "value").(int)
					if !ok {
						t.Errorf("%s %s: PriorityClass %v has value %v, which is not an integer", env, cell, dig(pc, "metadata", "name"), dig(pc, "value"))
					}
					classes[fmt.Sprint(dig(pc, "metadata", "name"))] = int64(value)
				}
			}

			checkClass := func(release, workload, class string) {
				value, defined := classes[class]
				switch {
				case class == "":
					t.Errorf("%s %s: %s %s runs at priority 0, below the tenant classes", env, cell, release, workload)
				case !defined:
					t.Errorf("%s %s: %s %s names PriorityClass %q, which the cell does not define", env, cell, release, workload, class)
				case value <= highestTenant:
					t.Errorf("%s %s: %s %s runs at %s (%d), not above the highest tenant class (%d)", env, cell, release, workload, class, value, highestTenant)
				}
			}
			checked := 0
			for release, out := range rendered {
				for _, w := range podTemplates(t, out) {
					checked++
					class, _ := dig(w.spec, "priorityClassName").(string)
					checkClass(release, w.name, class)
				}
			}
			for release, key := range private {
				if key == "" {
					continue
				}
				class, _ := dig(helmfileValues(t, helmfile, env, release, extraEnv...), key).(string)
				checkClass(release, "(every pod, through the value "+key+")", class)
			}
			if checked == 0 {
				t.Errorf("%s %s: the cell's releases render no pod: the release list is wrong", env, cell)
			}
		}
	}
}

type podTemplate struct {
	name string
	spec map[string]any
}

// podTemplates returns the pod spec of every workload in a render, named kind/name.
func podTemplates(t *testing.T, rendered string) []podTemplate {
	t.Helper()
	paths := map[string][]any{
		"Deployment":  {"spec", "template", "spec"},
		"StatefulSet": {"spec", "template", "spec"},
		"DaemonSet":   {"spec", "template", "spec"},
		"ReplicaSet":  {"spec", "template", "spec"},
		"Job":         {"spec", "template", "spec"},
		"CronJob":     {"spec", "jobTemplate", "spec", "template", "spec"},
		"Pod":         {"spec"},
	}
	var found []podTemplate
	for kind, path := range paths {
		for _, doc := range renderedObjectsOfKind(t, rendered, kind) {
			spec, _ := dig(doc, path...).(map[string]any)
			found = append(found, podTemplate{
				name: fmt.Sprintf("%s/%v", kind, dig(doc, "metadata", "name")),
				spec: spec,
			})
		}
	}
	return found
}
