// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"strings"
	"testing"
)

const agentCommand = "--context cell-1 -n loop-runtime-system get deployment loop-runtime-delivery-agent -o jsonpath={.spec.replicas}"

func TestDeliveryAgentReplicasReadsTheCellsAgent(t *testing.T) {
	replicas, installed, err := DeliveryAgentReplicas(context.Background(), answeringKubectl(map[string]string{agentCommand: "2"}), "cell-1")
	if err != nil || !installed || replicas != 2 {
		t.Fatalf("DeliveryAgentReplicas = %d, %v, %v; want 2 replicas installed", replicas, installed, err)
	}
	replicas, installed, err = DeliveryAgentReplicas(context.Background(), answeringKubectl(nil), "cell-1")
	if err != nil || installed || replicas != 0 {
		t.Fatalf("on a cell without the agent: %d, %v, %v; want it not installed and no error", replicas, installed, err)
	}
	failing := func(context.Context, ...string) (string, error) {
		return "", errString("kubectl: Unable to connect to the server")
	}
	if _, _, err := DeliveryAgentReplicas(context.Background(), failing, "cell-1"); err == nil {
		t.Fatal("a cell that cannot be read is taken for one without the agent")
	}
	if _, _, err := DeliveryAgentReplicas(context.Background(), answeringKubectl(map[string]string{agentCommand: "two"}), "cell-1"); err == nil {
		t.Fatal("replicas that are no number are read")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// The journey runs only where the agent runs and the gateway answers it; anywhere else it
// fails with the reason, never skips (#1395).
func TestDeliveryJourneyRefusesACellThatCannotRunIt(t *testing.T) {
	for name, tc := range map[string]struct {
		installed bool
		replicas  int
		claimed   bool
		want      string
	}{
		"no agent":         {false, 0, false, "cellDelivery.agent.enabled"},
		"agent scaled out": {true, 0, false, "0 replicas"},
		"no gateway":       {true, 2, false, "LOOP_RUNTIME_CELL_GATEWAY_ADDR"},
		"ready":            {true, 2, true, ""},
	} {
		got := DeliveryJourneyRefusal("cell-1", tc.installed, tc.replicas, tc.claimed)
		if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%s: refusal %q, want one naming %q", name, got, tc.want)
		}
	}
}
