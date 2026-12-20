// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"slices"
	"testing"

	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// A pod that names a PriorityClass the cell lacks is refused at admission, and the api
// renders every app pod with the class of its tenant's plan (getloopscale/loop-runtime#682).
// So every cell holds every tenant class before any app lands on it, whatever the plans of
// the tenants placed there: the cell helmfile installs the classes apiv1 lists, in every
// environment, with the value and preemption apiv1 gives them.
func TestEveryCellHoldsEveryTenantPriorityClass(t *testing.T) {
	want := make([]string, 0, len(apiv1.TenantPriorityClasses()))
	for _, class := range apiv1.TenantPriorityClasses() {
		want = append(want, fmt.Sprintf("%s value=%d preemption=%s globalDefault=false", class.Name, class.Value, class.Preemption))
	}
	slices.Sort(want)
	if len(want) == 0 {
		t.Fatal("apiv1 lists no tenant PriorityClass")
	}
	environments := map[string][]string{
		"staging": append(slices.Clone(stagingOutputs), "LOOP_RUNTIME_CELL_CONTEXT=cell-0"),
		"preprod": preprodOutputsForCell("cell-0"),
	}
	for env, outputs := range environments {
		rendered := helmfileTemplate(t, "cell.helmfile.yaml.gotmpl", env, "tenant-priority-classes",
			"infra/helm/tenant-priority-classes", outputs...)
		var got []string
		for _, pc := range renderedObjectsOfKind(t, rendered, "PriorityClass") {
			got = append(got, fmt.Sprintf("%v value=%v preemption=%v globalDefault=%v",
				dig(pc, "metadata", "name"), dig(pc, "value"), dig(pc, "preemptionPolicy"), dig(pc, "globalDefault")))
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s cells hold the PriorityClasses\n  %v\nwant\n  %v", env, got, want)
		}
	}
}
