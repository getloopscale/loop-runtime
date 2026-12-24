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
	for _, c := range cellRenders(t) {
		env, cell, extraEnv, rendered := c.env, c.cell, c.extraEnv, c.rendered
		private := map[string]string{} // release name to the value that names its class
		for _, r := range c.private {
			key, known := privateChartPriorityClassValue[r.Chart]
			if !known {
				t.Errorf("%s %s: %s installs %s from our private registry, which this test cannot render: name the value that sets its pods' PriorityClass in privateChartPriorityClassValue", env, cell, r.Name, r.Chart)
			}
			private[r.Name] = key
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
			class, _ := dig(helmfileValues(t, cellHelmfile, env, release, extraEnv...), key).(string)
			checkClass(release, "(every pod, through the value "+key+")", class)
		}
		if checked == 0 {
			t.Errorf("%s %s: the cell's releases render no pod: the release list is wrong", env, cell)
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

// cellHelmfile is the helmfile of a cell's releases.
const cellHelmfile = "cell.helmfile.yaml.gotmpl"

// cellRender is what the releases of one cell render in one environment.
type cellRender struct {
	env, cell string
	extraEnv  []string
	// rendered is each installed release's render, by release name.
	rendered map[string]string
	// private are the installed releases of our private registry, which a pull request
	// cannot pull and so no test can render.
	private []listedRelease
	// releases are every installed release, rendered or private.
	releases []listedRelease
}

// cellRenders renders every installed release of cell-0 and cell-1 in staging and preprod.
// The releases are read from the helmfile, so a release added there is rendered without a
// change here. Remote charts are rendered at their pinned versions, which needs the network.
func cellRenders(t *testing.T) []cellRender {
	t.Helper()
	var out []cellRender
	for _, env := range []string{"staging", "preprod"} {
		outputs := map[string][]string{"staging": stagingOutputs, "preprod": preprodOutputs}[env]
		for _, cell := range []string{"cell-0", "cell-1"} {
			c := cellRender{env: env, cell: cell, rendered: map[string]string{},
				extraEnv: append(slices.Concat(helmfileBuildEnv, outputs), "LOOP_RUNTIME_CELL_CONTEXT="+cell)}
			repos := upstreamRepositories(t, cellHelmfile, env, c.extraEnv)
			for _, r := range listReleases(t, cellHelmfile, env, c.extraEnv) {
				if !r.Installed {
					continue
				}
				c.releases = append(c.releases, r)
				if !isLocalChart(r.Chart) && isOurPrivateChart(repos[strings.SplitN(r.Chart, "/", 2)[0]].URL) {
					c.private = append(c.private, r)
					continue
				}
				if isLocalChart(r.Chart) && len(remoteDependencies(t, localChartDir(t, r.Chart))) == 0 {
					local, err := filepath.Rel(repoRoot(t), localChartDir(t, r.Chart))
					if err != nil {
						t.Fatal(err)
					}
					c.rendered[r.Name] = helmfileTemplate(t, cellHelmfile, env, r.Name, local, c.extraEnv...)
				} else {
					c.rendered[r.Name] = renderThirdPartyRelease(t, cellHelmfile, env, r.Name, c.extraEnv...)
				}
			}
			out = append(out, c)
		}
	}
	return out
}
