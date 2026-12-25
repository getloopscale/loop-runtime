// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

// loop-edge's resolver reads the routes store the API writes (#1632), as the role
// infra-live's identity/core-loop-edge creates for loop-runtime-system:loop-edge, named
// `<namePrefix>-core-loop-edge`. A role of another name is never assumed, and a store
// other than the API's leaves every custom domain without a cell.
func TestTheEdgeFleetReadsTheAPIsRoutesStoreAsItsOwnRole(t *testing.T) {
	for _, c := range []struct {
		env, role, kvs string
		outputs        []string
	}{
		{"staging", "arn:aws:iam::000000000000:role/loop-runtime-staging-core-loop-edge", stagingEdgeKVSArn, append([]string{"LOOP_RUNTIME_CELL_ORIGINS=cell-0=origin-cell-0.example"}, stagingOutputs...)},
		{"preprod", "arn:aws:iam::697741969364:role/loop-runtime-preprod-core-loop-edge", "arn:aws:cloudfront::697741969364:key-value-store/edge-routes-test", preprodOutputs},
	} {
		t.Run(c.env, func(t *testing.T) {
			rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", c.env, "loop-edge", "charts/loop-edge", c.outputs...)
			sa := renderedObject(t, rendered, "ServiceAccount", "loop-edge")
			if sa == nil {
				t.Fatal("loop-edge renders no ServiceAccount loop-edge")
			}
			annotations, _ := dig(sa, "metadata", "annotations").(map[string]any)
			if got := annotations["eks.amazonaws.com/role-arn"]; got != c.role {
				t.Errorf("loop-edge ServiceAccount role-arn = %v, want %s", got, c.role)
			}
			deployment := renderedObject(t, rendered, "Deployment", "loop-edge")
			if deployment == nil {
				t.Fatal("loop-edge renders no Deployment loop-edge")
			}
			if got := containerEnv(t, deployment, "edge-resolver", "EDGE_RESOLVER_KVS_ARN"); got != c.kvs {
				t.Errorf("the resolver reads %q, want the store the API writes, %s", got, c.kvs)
			}
		})
	}
}

func containerEnv(t *testing.T, deployment map[string]any, container, name string) string {
	t.Helper()
	containers, _ := dig(deployment, "spec", "template", "spec", "containers").([]any)
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		if cm["name"] != container {
			continue
		}
		env, _ := cm["env"].([]any)
		for _, e := range env {
			em, _ := e.(map[string]any)
			if em["name"] == name {
				v, _ := em["value"].(string)
				return v
			}
		}
		t.Fatalf("container %s sets no %s", container, name)
	}
	t.Fatalf("the Deployment has no container %s", container)
	return ""
}
