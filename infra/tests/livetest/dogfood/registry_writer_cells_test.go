// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"reflect"
	"testing"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// The cells that have a registry writer are read from the ClusterCredentials deployed on core,
// as the tenant operator's factory reads them.
func TestPlatformCellsTellTheCellsThatHaveARegistryWriter(t *testing.T) {
	operator := credential("cell-1", "cell-1", true)
	operator["spec"].(map[string]any)["delivery"] = "Operator"
	operator["spec"].(map[string]any)["registryWriter"] = map[string]any{"secretRef": map[string]any{"name": "cell-1-registry-writer-kubeconfig"}}
	kubectl := answeringKubectl(map[string]string{credentialsCommand: credentialList(t,
		credential("cell-0", "cell-0", true), operator)})

	cells, err := PlatformCells(context.Background(), kubectl, "core")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := RegistryWriterCells(cells), []string{"cell-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registry writer cells = %v, want %v", got, want)
	}
}

// The two alerts on the registry writer's token read one series per writer cell: each such
// cell must export both, and an environment with none has nothing they cover.
func TestTheRegistryWriterSeriesAreRequiredOncePerWriterCell(t *testing.T) {
	base := map[string]alertsignals.Unseen{`loop_runtime_rollbacks_total`: {Reason: "no rollback yet", Evidence: "up"}}
	for name, cells := range map[string][]string{"one writer cell": {"cell-1"}, "none": {}} {
		got, err := withRegistryWriterCells(base, cells)
		if err != nil {
			t.Fatal(err)
		}
		for _, selector := range []string{registryWriterExpiry, registryWriterRenewalFailures} {
			u, ok := got[selector]
			if !ok || u.Scope == nil || u.Scope.Label != "cell" || !reflect.DeepEqual(u.Scope.Values, cells) {
				t.Errorf("%s: %s is %+v, want scoped to the cells %v", name, selector, u, cells)
			}
		}
		if _, ok := got[`loop_runtime_rollbacks_total`]; !ok || len(base) != 1 {
			t.Errorf("%s: the other entries changed", name)
		}
	}
	if _, err := withRegistryWriterCells(map[string]alertsignals.Unseen{registryWriterExpiry: {Reason: "r", Evidence: "up"}}, nil); err == nil {
		t.Error("a selector excused twice was taken")
	}
}
