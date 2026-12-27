// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// DeliveryAgentDeployment is a cell's delivery agent, which the admission policies chart
// installs in loop-runtime-system when cellDelivery.agent.enabled is true.
const DeliveryAgentDeployment = "loop-runtime-delivery-agent"

// DeliveryAgentReplicas reads spec.replicas of the cell's delivery agent. installed is false
// when the cell has no agent; any other failure to read is an error.
func DeliveryAgentReplicas(ctx context.Context, kubectl Kubectl, cell string) (replicas int, installed bool, err error) {
	out, err := kubectl(ctx, "--context", cell, "-n", platformNamespace, "get", "deployment", DeliveryAgentDeployment, "-o", "jsonpath={.spec.replicas}")
	if err != nil {
		if strings.Contains(err.Error(), "NotFound") {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("read the delivery agent on %s: %w", cell, err)
	}
	replicas, err = strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, false, fmt.Errorf("the delivery agent on %s has spec.replicas %q", cell, out)
	}
	return replicas, true, nil
}

// DeliveryJourneyRefusal says why the cell cannot run the silent delivery journey, or ""
// when it can: the agent must run there, and the API's cell gateway must have answered its
// claims (claimed: the outbox recorded a recent claim of the cell).
func DeliveryJourneyRefusal(cell string, installed bool, replicas int, claimed bool) string {
	switch {
	case !installed:
		return fmt.Sprintf("%s runs no %s: the journey belongs in JOURNEYS only where cellDelivery.agent.enabled is true (#1094)", cell, DeliveryAgentDeployment)
	case replicas == 0:
		return fmt.Sprintf("%s has %s at 0 replicas before the journey stops it: an earlier run did not restore it", cell, DeliveryAgentDeployment)
	case !claimed:
		return fmt.Sprintf("%s runs %s but the API's outbox recorded no recent claim of the cell: the cell gateway is off (LOOP_RUNTIME_CELL_GATEWAY_ADDR unset) or does not serve the cell", cell, DeliveryAgentDeployment)
	}
	return ""
}
