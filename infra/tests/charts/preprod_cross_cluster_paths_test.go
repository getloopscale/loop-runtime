// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The chart half of two paths between preprod's clusters. The security group half is
// infra-live's: core's nodes are let in to port 30200 of the secrets cluster's, and every
// node reaches any address of the VPC.

// Core reaches OpenBao at its node port, from a node address of the VPC.
func TestPreprodOpenBaoAdmitsCoreAtTheNodePortInfraLiveOpens(t *testing.T) {
	values := helmfileValues(t, "secrets.helmfile.yaml.gotmpl", "preprod", "openbao", environmentOutputs("preprod")...)
	if got := fmt.Sprint(dig(values, "server", "service", "nodePort")); got != "30200" {
		t.Errorf("node port = %s, want 30200, the one eks-secrets opens to core", got)
	}
	rules, _ := dig(values, "server", "networkPolicy", "ingress").([]any)
	admitted := false
	for _, r := range rules {
		if dig(r, "from", 0, "ipBlock", "cidr") == "10.50.0.0/16" && fmt.Sprint(dig(r, "ports", 0, "port")) == "8200" {
			admitted = true
		}
	}
	if !admitted {
		t.Errorf("the NetworkPolicy does not admit preprod's VPC to port 8200: %v", rules)
	}
}

// The secrets cluster sends its logs and metrics through two load balancers. They are
// internal, and no annotation narrows who may connect: the controller's group would then
// leave the secrets cluster out.
func TestPreprodLogAndMetricsLoadBalancersAdmitTheOtherClusters(t *testing.T) {
	outputs := environmentOutputs("preprod")
	loki := helmfileValues(t, "build.helmfile.yaml.gotmpl", "preprod", "loki", outputs...)
	store := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "metrics-store", outputs...)

	objects := map[string]any{}
	extra, _ := loki["extraObjects"].([]any)
	manifests, _ := store["extraManifests"].([]any)
	for _, m := range manifests {
		var object any
		if err := yaml.Unmarshal([]byte(fmt.Sprint(m)), &object); err != nil {
			t.Fatal(err)
		}
		extra = append(extra, object)
	}
	for _, o := range extra {
		if dig(o, "kind") == "Ingress" {
			objects[fmt.Sprint(dig(o, "metadata", "name"))] = o
		}
	}
	for _, name := range []string{"loki-internal", "metrics-store-internal"} {
		annotations, _ := dig(objects[name], "metadata", "annotations").(map[string]any)
		if got := annotations["alb.ingress.kubernetes.io/scheme"]; got != "internal" {
			t.Errorf("%s: scheme = %v, want internal", name, got)
		}
		for annotation := range annotations {
			if strings.HasSuffix(annotation, "/inbound-cidrs") || strings.HasSuffix(annotation, "/security-groups") {
				t.Errorf("%s: %s narrows who reaches it", name, annotation)
			}
		}
	}
}
