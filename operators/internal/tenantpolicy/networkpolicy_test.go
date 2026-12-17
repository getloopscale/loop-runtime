// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantpolicy

import (
	"context"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

const testNamespace = "loop-runtime-tn-0123456789abcdef-app-production"

// egressOf applies the tenant policies with the given egress settings and returns the
// allow-egress policy the cluster ends up holding.
func egressOf(t *testing.T, egress EgressPolicy) networkingv1.NetworkPolicy {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := networkingv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	if err := ApplyTenantNetworkPolicies(context.Background(), c, testNamespace, "traefik", "networkpolicy", constants.ManagedByEnvironmentController, egress); err != nil {
		t.Fatalf("ApplyTenantNetworkPolicies: %v", err)
	}
	var np networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: constants.NetworkPolicyAllowEgress}, &np); err != nil {
		t.Fatalf("get %s: %v", constants.NetworkPolicyAllowEgress, err)
	}
	return np
}

// ipRules are the egress rules that reach addresses outside the cluster, by ipBlock.
func ipRules(np networkingv1.NetworkPolicy) []networkingv1.NetworkPolicyEgressRule {
	var out []networkingv1.NetworkPolicyEgressRule
	for _, rule := range np.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock != nil {
				out = append(out, rule)
				break
			}
		}
	}
	return out
}

func tcpPorts(rule networkingv1.NetworkPolicyEgressRule) []int32 {
	var ports []int32
	for _, p := range rule.Ports {
		if p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP || p.Port == nil {
			continue
		}
		ports = append(ports, p.Port.IntVal)
	}
	slices.Sort(ports)
	return ports
}

// A tenant app reaches the internet on HTTP and HTTPS and nothing private: every range a
// pod could use to reach the cluster, the VPC or the instance metadata is an exception.
// Mail ports (25, 465, 587) stay closed because the rule names 80 and 443 and no other
// port, which this test pins.
func TestTenantEgressReachesTheInternetOnHTTPAndHTTPSOnly(t *testing.T) {
	np := egressOf(t, EgressPolicy{})

	wantExcept := map[string][]string{
		"0.0.0.0/0": {"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"},
		"::/0":      {"fc00::/7", "fe80::/10"},
	}
	seen := map[string]bool{}
	for _, rule := range ipRules(np) {
		if got := tcpPorts(rule); !slices.Equal(got, []int32{80, 443}) {
			t.Errorf("internet rule opens TCP ports %v, want exactly [80 443] (mail ports 25, 465 and 587 must stay closed)", got)
		}
		if len(rule.Ports) != 2 {
			t.Errorf("internet rule has %d ports, want 2 (TCP 80 and 443 only)", len(rule.Ports))
		}
		for _, peer := range rule.To {
			if peer.IPBlock == nil {
				t.Errorf("internet rule mixes a selector peer with its ipBlocks: %+v", peer)
				continue
			}
			want, ok := wantExcept[peer.IPBlock.CIDR]
			if !ok {
				t.Errorf("unexpected ipBlock %s", peer.IPBlock.CIDR)
				continue
			}
			got := slices.Clone(peer.IPBlock.Except)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("ipBlock %s excepts %v, want %v", peer.IPBlock.CIDR, got, want)
			}
			seen[peer.IPBlock.CIDR] = true
		}
	}
	for cidr := range wantExcept {
		if !seen[cidr] {
			t.Errorf("no egress rule to %s: tenant apps cannot reach the internet", cidr)
		}
	}
}

// The rule to the API server's namespace matched no pod (the API server runs on the host
// network) and apps run without a service account token, so it is gone.
func TestTenantEgressHasNoRuleToTheDefaultNamespace(t *testing.T) {
	np := egressOf(t, EgressPolicy{})
	for _, rule := range np.Spec.Egress {
		for _, peer := range rule.To {
			if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[constants.KubeMetadataNameLabel] == constants.NamespaceDefault {
				t.Errorf("egress rule to the %s namespace is still there: %+v", constants.NamespaceDefault, rule)
			}
		}
	}
}

// DNS and the namespace's own pods stay reachable.
func TestTenantEgressKeepsDNSAndTheNamespace(t *testing.T) {
	np := egressOf(t, EgressPolicy{})
	var dns, self bool
	for _, rule := range np.Spec.Egress {
		for _, peer := range rule.To {
			if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[constants.KubeMetadataNameLabel] == constants.NamespaceKubeSystem {
				for _, p := range rule.Ports {
					if p.Port != nil && p.Port.IntVal == constants.PortDNS {
						dns = true
					}
				}
			}
			if peer.PodSelector != nil && peer.NamespaceSelector == nil && len(peer.PodSelector.MatchLabels) == 0 {
				self = true
			}
		}
	}
	if !dns {
		t.Error("no DNS rule to kube-system")
	}
	if !self {
		t.Error("no rule to the namespace's own pods")
	}
}

// An app reaches the platform's database entry, and only that address, on the PostgreSQL
// port (getloopscale/loop-runtime#666).
func TestTenantEgressReachesTheDatabaseEntryOnly(t *testing.T) {
	np := egressOf(t, EgressPolicy{DatabaseCIDRs: []string{"203.0.113.10/32"}})
	var found bool
	for _, rule := range ipRules(np) {
		if !slices.Equal(tcpPorts(rule), []int32{5432}) {
			continue
		}
		found = true
		if len(rule.To) != 1 || rule.To[0].IPBlock.CIDR != "203.0.113.10/32" || len(rule.To[0].IPBlock.Except) != 0 {
			t.Errorf("database rule reaches %+v, want only 203.0.113.10/32", rule.To)
		}
	}
	if !found {
		t.Fatal("no egress rule to the database entry on TCP 5432")
	}

	for _, rule := range ipRules(egressOf(t, EgressPolicy{})) {
		if slices.Contains(tcpPorts(rule), 5432) {
			t.Errorf("without a database entry, a rule still opens TCP 5432: %+v", rule)
		}
	}
}

func TestParseEgressPolicy(t *testing.T) {
	got, err := ParseEgressPolicy(" 203.0.113.10/32 , 198.51.100.0/28,")
	if err != nil {
		t.Fatalf("ParseEgressPolicy: %v", err)
	}
	if !slices.Equal(got.DatabaseCIDRs, []string{"203.0.113.10/32", "198.51.100.0/28"}) {
		t.Errorf("DatabaseCIDRs = %v", got.DatabaseCIDRs)
	}
	if empty, err := ParseEgressPolicy(""); err != nil || len(empty.DatabaseCIDRs) != 0 {
		t.Errorf("empty value: %v, %v", empty, err)
	}
	for _, bad := range []string{"203.0.113.10", "db.example.com", "10.0.0.0/8", "0.0.0.0/0"} {
		if _, err := ParseEgressPolicy(bad); err == nil {
			t.Errorf("ParseEgressPolicy(%q) accepted it", bad)
		}
	}
}

// The admission policy of the cells keeps a tenant from changing or deleting a NetworkPolicy
// that carries the managed-by label of the controller that wrote it, so each of the three
// carries it, with the value of its caller.
func TestTenantNetworkPoliciesCarryTheManagedByLabel(t *testing.T) {
	for _, controller := range []string{constants.ManagedByEnvironmentController, constants.ManagedByPreviewController} {
		scheme := runtime.NewScheme()
		if err := networkingv1.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		// A deny-all written before the label existed is labelled on the next reconcile.
		stale := &networkingv1.NetworkPolicy{}
		stale.Name, stale.Namespace = constants.NetworkPolicyDenyAll, testNamespace
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
		if err := ApplyTenantNetworkPolicies(context.Background(), c, testNamespace, "traefik", "networkpolicy", controller, EgressPolicy{}); err != nil {
			t.Fatalf("ApplyTenantNetworkPolicies: %v", err)
		}
		for _, name := range []string{constants.NetworkPolicyDenyAll, constants.NetworkPolicyAllowIngress, constants.NetworkPolicyAllowEgress} {
			var np networkingv1.NetworkPolicy
			if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNamespace, Name: name}, &np); err != nil {
				t.Fatalf("get %s: %v", name, err)
			}
			if got := np.Labels[constants.LabelManagedBy]; got != controller {
				t.Errorf("%s: %s = %q, want %q", name, constants.LabelManagedBy, got, controller)
			}
		}
	}
}
