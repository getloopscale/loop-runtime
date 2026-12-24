// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func cellDeliveryAgentValues() map[string]string {
	return map[string]string{
		"cellDelivery.agent.enabled":    "true",
		"cellDelivery.agent.cellID":     "cell-0",
		"cellDelivery.agent.gatewayURL": "https://cells.example",
		"cellDelivery.agent.image.tag":  "develop-abc1234",
	}
}

// The delivery agent runs as the agent's ServiceAccount, with the cell's credentials
// mounted as a whole Secret volume (a subPath mount would never see a rotation), and its
// leader election lease as the only one it may take.
func TestAdmissionPoliciesChart_DeliveryAgentRunsAsTheAgent(t *testing.T) {
	chart := publishedChart(t, "loop-runtime-admission-policies")
	rendered := renderChart(t, chart, "admission-policies", cellDeliveryAgentValues())

	deploy := renderedObject(t, rendered, "Deployment", "loop-runtime-delivery-agent")
	if deploy == nil {
		t.Fatal("no loop-runtime-delivery-agent Deployment")
	}
	pod := dig(deploy, "spec", "template", "spec")
	// The image runs as the distroless nonroot user (65532); a Secret volume's files are
	// root's, readable by the group, so the pod's fsGroup must be that user's group.
	if g := dig(pod, "securityContext", "fsGroup"); fmt.Sprint(g) != "65532" {
		t.Errorf("fsGroup = %v, want 65532, the image's user, to read the credentials", g)
	}
	if sa := dig(pod, "serviceAccountName"); sa != "loop-runtime-delivery-agent" {
		t.Errorf("serviceAccountName = %v, want loop-runtime-delivery-agent", sa)
	}
	if n := dig(deploy, "spec", "replicas"); fmt.Sprint(n) != "2" {
		t.Errorf("replicas = %v, want 2", n)
	}
	containers := asSlice(dig(pod, "containers"))
	if len(containers) != 1 {
		t.Fatalf("%d containers, want 1", len(containers))
	}
	var args []string
	for _, a := range asSlice(dig(containers[0], "args")) {
		args = append(args, a.(string))
	}
	for _, want := range []string{
		"--controller=delivery-agent", "--cell-id=cell-0", "--gateway-url=https://cells.example",
		"--credentials-dir=/var/run/loop-runtime/cell",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("args %v lack %s", args, want)
		}
	}
	if img := dig(containers[0], "image"); img != "loopruntime-cell-operator:develop-abc1234" {
		t.Errorf("image = %v", img)
	}
	for _, m := range asSlice(dig(containers[0], "volumeMounts")) {
		if dig(m, "subPath") != nil {
			t.Errorf("volume mount %v uses subPath", m)
		}
	}
	volumes := asSlice(dig(pod, "volumes"))
	if len(volumes) != 1 || dig(volumes[0], "secret", "secretName") != "loop-runtime-cell-delivery-credentials" {
		t.Fatalf("volumes = %v, want the credentials Secret", volumes)
	}
	var keys []string
	for _, item := range asSlice(dig(volumes[0], "secret", "items")) {
		keys = append(keys, dig(item, "key").(string))
	}
	if strings.Join(keys, ",") != "tls.crt,tls.key,ca.crt" {
		t.Errorf("credential keys = %v", keys)
	}

	role := renderedObject(t, rendered, "Role", "loop-runtime-delivery-agent-leader-election")
	if role == nil || dig(role, "metadata", "namespace") != "loop-runtime-system" {
		t.Fatalf("leader election Role = %v, want one in loop-runtime-system", role)
	}
	for _, r := range asSlice(dig(role, "rules")) {
		for _, res := range asSlice(dig(r, "resources")) {
			if res != "leases" && res != "events" {
				t.Errorf("leader election Role grants %v", res)
			}
		}
	}
	binding := renderedObject(t, rendered, "RoleBinding", "loop-runtime-delivery-agent-leader-election")
	subjects := asSlice(dig(binding, "subjects"))
	if len(subjects) != 1 || dig(subjects[0], "name") != "loop-runtime-delivery-agent" {
		t.Errorf("leader election subjects = %v", subjects)
	}
}

// Off by default: a cell without its certificate runs no agent.
func TestAdmissionPoliciesChart_DeliveryAgentIsOffByDefault(t *testing.T) {
	chart := publishedChart(t, "loop-runtime-admission-policies")
	rendered := renderChart(t, chart, "admission-policies", nil)
	if renderedObject(t, rendered, "Deployment", "loop-runtime-delivery-agent") != nil {
		t.Fatal("the agent renders without being enabled")
	}
}

// The chart refuses an agent it cannot run.
func TestAdmissionPoliciesChart_DeliveryAgentNeedsCellGatewayAndImage(t *testing.T) {
	chart := publishedChart(t, "loop-runtime-admission-policies")
	for name, change := range map[string][2]string{
		"no cell":            {"cellDelivery.agent.cellID", ""},
		"no gateway":         {"cellDelivery.agent.gatewayURL", ""},
		"plain http gateway": {"cellDelivery.agent.gatewayURL", "http://cells.example"},
		"gateway with path":  {"cellDelivery.agent.gatewayURL", "https://cells.example/v1"},
		"no image":           {"cellDelivery.agent.image.tag", ""},
		"no credentials":     {"cellDelivery.agent.credentialsSecret", ""},
		"credentials unset":  {"cellDelivery.agent.credentialsSecret", "null"},
		"repository unset":   {"cellDelivery.agent.image.repository", "null"},
	} {
		set := cellDeliveryAgentValues()
		set[change[0]] = change[1]
		if _, err := renderChartE(t, chart, "admission-policies", set); err == nil {
			t.Errorf("%s: the chart renders", name)
		}
	}
}

// The agent serves its readiness, which fails on the leader once the gateway stops
// answering, and its round metrics on a port the cell's Prometheus scrapes by the pod's
// annotations (#1395).
func TestAdmissionPoliciesChart_DeliveryAgentExportsItsProgress(t *testing.T) {
	chart := publishedChart(t, "loop-runtime-admission-policies")
	rendered := renderChart(t, chart, "admission-policies", cellDeliveryAgentValues())
	deploy := renderedObject(t, rendered, "Deployment", "loop-runtime-delivery-agent")
	if deploy == nil {
		t.Fatal("no loop-runtime-delivery-agent Deployment")
	}
	annotations := dig(deploy, "spec", "template", "metadata", "annotations")
	if dig(annotations, "prometheus.io/scrape") != "true" || dig(annotations, "prometheus.io/port") != "8080" {
		t.Errorf("pod annotations = %v, want a scrape of port 8080", annotations)
	}
	containers := asSlice(dig(deploy, "spec", "template", "spec", "containers"))
	if len(containers) != 1 {
		t.Fatalf("%d containers, want 1", len(containers))
	}
	var args []string
	for _, a := range asSlice(dig(containers[0], "args")) {
		args = append(args, a.(string))
	}
	if !slices.Contains(args, "--metrics-bind-address=:8080") {
		t.Errorf("args %v do not serve the metrics on :8080", args)
	}
	serves := slices.ContainsFunc(asSlice(dig(containers[0], "ports")), func(p any) bool {
		return dig(p, "name") == "metrics" && fmt.Sprint(dig(p, "containerPort")) == "8080"
	})
	if !serves {
		t.Errorf("ports %v have no metrics port 8080", dig(containers[0], "ports"))
	}
	if path := dig(containers[0], "readinessProbe", "httpGet", "path"); path != "/readyz" {
		t.Errorf("readiness probe path = %v, want /readyz", path)
	}
}
