// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package runpolicy

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

const ns = "env-run-test"

func reader(t *testing.T, policies ...networkingv1.NetworkPolicy) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := networkingv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	for i := range policies {
		b = b.WithObjects(&policies[i])
	}
	return b.Build()
}

func TestVerifyAcceptsExactlyTheDesiredPolicies(t *testing.T) {
	if err := Verify(context.Background(), reader(t, Desired(ns)...), ns); err != nil {
		t.Fatalf("the desired policies: %v", err)
	}
}

func TestVerifyIgnoresPoliciesOfOtherNamespaces(t *testing.T) {
	other := Desired("elsewhere")[0]
	other.Name = "allow-everything"
	other.Spec = networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}, Egress: []networkingv1.NetworkPolicyEgressRule{{}}}
	if err := Verify(context.Background(), reader(t, append(Desired(ns), other)...), ns); err != nil {
		t.Fatalf("a policy of another namespace: %v", err)
	}
}

// Each change a run must not start under: the policies add up, so an extra one widens the
// pod's reach, and a missing or changed one may too.
func TestVerifyRefusesEveryDifference(t *testing.T) {
	udp := corev1.ProtocolUDP
	dns := intstr.FromInt32(53)
	cases := map[string]func([]networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy{
		"an extra policy that opens DNS": func(p []networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy {
			return append(p, networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "allow-dns", Namespace: ns, Labels: map[string]string{constants.LabelManagedBy: constants.ManagedByTenantController}},
				Spec: networkingv1.NetworkPolicySpec{
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
					Egress:      []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}}}},
				},
			})
		},
		"the deny-all missing": func(p []networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy { return p[1:] },
		"the gate rule missing": func(p []networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy { return p[:1] },
		"the gate rule open to any pod of the gate's namespace": func(p []networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy {
			p[1].Spec.Egress[0].To[0].PodSelector = nil
			return p
		},
		"the gate rule on every port": func(p []networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy {
			p[1].Spec.Egress[0].Ports = nil
			return p
		},
		"the deny-all without egress": func(p []networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy {
			p[0].Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
			return p
		},
		"a policy without the tenant controller's label": func(p []networkingv1.NetworkPolicy) []networkingv1.NetworkPolicy {
			p[0].Labels = nil
			return p
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			err := Verify(context.Background(), reader(t, change(Desired(ns))...), ns)
			if !errors.Is(err, ErrPolicyDrift) {
				t.Fatalf("Verify: %v, want ErrPolicyDrift", err)
			}
		})
	}
}

func TestVerifyReturnsAFailedReadAsItIs(t *testing.T) {
	boom := errors.New("api server unavailable")
	c := interceptor.NewClient(reader(t), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return boom },
	})
	err := Verifier{Reader: c}.Verify(context.Background(), ns)
	if !errors.Is(err, boom) || errors.Is(err, ErrPolicyDrift) {
		t.Fatalf("Verify on a failed read: %v, want the read's error and not drift", err)
	}
}
