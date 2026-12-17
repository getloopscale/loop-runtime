// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenantpolicy

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

// ApplyTenantNetworkPolicies creates or updates the canonical defense-in-depth
// NetworkPolicy triplet (deny-all + allow-ingress + allow-egress) in the given
// tenant or preview namespace. Phase 3 cross-package helper: previously
// inlined 3 separate reconcile*Policy functions duplicated in 2 sites:
//   - internal/tenant/environment_network.go    (runtime tenant namespace)
//   - internal/preview/preview_resources.go     (preview namespace)
//
// ingressNamespace is the namespace where the Traefik ingress controller runs
// (resolved by each caller via its own ingressNS() method — typically
// constants.NamespaceIngress or overridden by IngressNamespace).
//
// errCtx is the human-readable error context (e.g., "networkpolicy" or
// "preview networkpolicy") so each call site preserves its existing
// error-wrap message format used by audit/log scans.
//
// managedBy is the value of constants.LabelManagedBy each policy carries: the controller
// that owns the namespace. The cells' admission policy keeps a NetworkPolicy with that label
// from being changed or deleted by anyone but the platform.
//
// egress says what the namespace may reach beyond DNS, its own pods and the internet
// over HTTP and HTTPS (EgressPolicy).
func ApplyTenantNetworkPolicies(ctx context.Context, c client.Client, nsName, ingressNamespace, errCtx, managedBy string, egress EgressPolicy) error {
	if err := applyDenyAllNetworkPolicy(ctx, c, nsName, errCtx, managedBy); err != nil {
		return err
	}
	if err := applyAllowIngressNetworkPolicy(ctx, c, nsName, ingressNamespace, errCtx, managedBy); err != nil {
		return err
	}
	return applyAllowEgressNetworkPolicy(ctx, c, nsName, errCtx, managedBy, egress)
}

// labelManagedBy sets the owner label on a policy, keeping its other labels.
func labelManagedBy(np *networkingv1.NetworkPolicy, managedBy string) {
	if np.Labels == nil {
		np.Labels = map[string]string{}
	}
	np.Labels[constants.LabelManagedBy] = managedBy
}

func applyDenyAllNetworkPolicy(ctx context.Context, c client.Client, nsName, errCtx, managedBy string) error {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      constants.NetworkPolicyDenyAll,
			Namespace: nsName,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, c, np, func() error {
		labelManagedBy(np, managedBy)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
				networkingv1.PolicyTypeEgress,
			},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s %s/%s: %w", errCtx, nsName, constants.NetworkPolicyDenyAll, err)
	}
	return nil
}

func applyAllowIngressNetworkPolicy(ctx context.Context, c client.Client, nsName, ingressNamespace, errCtx, managedBy string) error {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      constants.NetworkPolicyAllowIngress,
			Namespace: nsName,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, c, np, func() error {
		labelManagedBy(np, managedBy)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
			},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					From: []networkingv1.NetworkPolicyPeer{
						{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									constants.KubeMetadataNameLabel: ingressNamespace,
								},
							},
						},
					},
				},
			},
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s %s/%s: %w", errCtx, nsName, constants.NetworkPolicyAllowIngress, err)
	}
	return nil
}

// EgressPolicy is what a tenant namespace may reach beyond DNS and its own pods, on top of
// the internet over HTTP and HTTPS that every tenant namespace gets.
type EgressPolicy struct {
	// DatabaseCIDRs are the public addresses of the platform's database entry
	// (tenantPostgres.proxy.publicHost). Apps run in the cells and the entry in core, so an
	// app reaches its database through these addresses on TCP 5432. The proxy behind them
	// decides which database a client may open (getloopscale/loop-runtime#666).
	DatabaseCIDRs []string
}

// PortPostgres is the port of the platform's database entry.
const PortPostgres int32 = 5432

// ParseEgressPolicy reads TENANT_DATABASE_EGRESS_CIDRS, a comma separated list of CIDRs.
// A private, shared or catch-all range is refused: it would reopen what internetExcept
// closes.
func ParseEgressPolicy(databaseCIDRs string) (EgressPolicy, error) {
	var policy EgressPolicy
	for _, part := range strings.Split(databaseCIDRs, ",") {
		raw := strings.TrimSpace(part)
		if raw == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return EgressPolicy{}, fmt.Errorf("TENANT_DATABASE_EGRESS_CIDRS: %q is not a CIDR: %w", raw, err)
		}
		for _, closed := range internetExcept[prefix.Addr().Is4()] {
			if netip.MustParsePrefix(closed).Overlaps(prefix) {
				return EgressPolicy{}, fmt.Errorf("TENANT_DATABASE_EGRESS_CIDRS: %s overlaps %s, which tenant apps must not reach", raw, closed)
			}
		}
		if prefix.Bits() == 0 {
			return EgressPolicy{}, fmt.Errorf("TENANT_DATABASE_EGRESS_CIDRS: %s opens every address", raw)
		}
		policy.DatabaseCIDRs = append(policy.DatabaseCIDRs, prefix.String())
	}
	return policy, nil
}

// internetExcept are the ranges the internet rule leaves out, by address family (true is
// IPv4): RFC 1918 private ranges, which hold the VPC and on EKS the pod and service
// CIDRs; 100.64.0.0/10, the shared range the staging pod CIDR comes from; 169.254.0.0/16,
// link-local, which holds the instance metadata service; and for IPv6 the unique local
// (fc00::/7, which covers fd00::/8) and link-local ranges.
var internetExcept = map[bool][]string{
	true:  {"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"},
	false: {"fc00::/7", "fe80::/10"},
}

func applyAllowEgressNetworkPolicy(ctx context.Context, c client.Client, nsName, errCtx, managedBy string, egress EgressPolicy) error {
	dnsPort := intstr.FromInt32(constants.PortDNS)
	httpPort := intstr.FromInt32(constants.PortHTTP)
	httpsPort := intstr.FromInt32(constants.PortHTTPS)
	postgresPort := intstr.FromInt32(PortPostgres)
	udp := corev1.ProtocolUDP
	tcp := corev1.ProtocolTCP

	rules := []networkingv1.NetworkPolicyEgressRule{
		// DNS to kube-system, over UDP and over TCP for answers that do not fit a datagram.
		{
			To: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{constants.KubeMetadataNameLabel: constants.NamespaceKubeSystem},
				},
			}},
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: &udp, Port: &dnsPort},
				{Protocol: &tcp, Port: &dnsPort},
			},
		},
		// The namespace's own pods.
		{To: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}},
		// The internet over HTTP and HTTPS (getloopscale/loop-runtime#665). Only these two
		// ports: mail (25, 465, 587) and every other port stay closed. No rule reaches the
		// API server: apps run without a service account token.
		{
			To: []networkingv1.NetworkPolicyPeer{
				{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: internetExcept[true]}},
				{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: internetExcept[false]}},
			},
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: &tcp, Port: &httpPort},
				{Protocol: &tcp, Port: &httpsPort},
			},
		},
	}
	if len(egress.DatabaseCIDRs) > 0 {
		peers := make([]networkingv1.NetworkPolicyPeer, 0, len(egress.DatabaseCIDRs))
		for _, cidr := range egress.DatabaseCIDRs {
			peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
		}
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To:    peers,
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &postgresPort}},
		})
	}

	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      constants.NetworkPolicyAllowEgress,
			Namespace: nsName,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, c, np, func() error {
		labelManagedBy(np, managedBy)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      rules,
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s %s/%s: %w", errCtx, nsName, constants.NetworkPolicyAllowEgress, err)
	}
	return nil
}
