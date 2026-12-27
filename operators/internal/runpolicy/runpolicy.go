// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package runpolicy holds the network policies of an environment's run namespace, where the
// Jobs of workflow runs execute, and the check the run controller makes before it releases a
// Job.
//
// A run's pod reaches the run gate and nothing else: no DNS, no other pod, no API server, no
// internet. It finds the gate through a host alias the controller writes on the pod, so the
// namespace needs no resolver, and no DNS query can carry data out. Nothing reaches the pod.
//
// NetworkPolicies add up: any policy in the namespace beyond these two widens what a pod may
// reach. Verify therefore takes the namespace's policies as they are and refuses a set that
// differs from Desired in any way, an extra policy included.
package runpolicy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/constants"
)

const (
	// PolicyDenyAll denies every ingress and egress of the namespace's pods.
	PolicyDenyAll = "run-deny-all"
	// PolicyAllowRunGate lets the pods open TCP connections to the run gate's port.
	PolicyAllowRunGate = "run-allow-run-gate"

	// RunGateNamespace is where the run gate runs.
	RunGateNamespace = constants.NamespacePlatformSystem
	// RunGateAppName is the app.kubernetes.io/name label of the run gate's pods.
	RunGateAppName = "loop-runtime-run-gate"
	// RunGatePort is the run gate's container port.
	RunGatePort int32 = 8443

	labelAppName = "app.kubernetes.io/name"
)

// ErrPolicyDrift reports that the namespace's policies are not exactly Desired: a policy is
// missing, changed, unlabelled or extra. The run controller holds the Job suspended.
var ErrPolicyDrift = errors.New("run namespace network policies differ from the policies a run needs")

// Desired returns the policies of a run namespace, labelled as the tenant controller's so the
// cells' admission policy keeps anyone else from changing them.
func Desired(namespace string) []networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
	port := intstr.FromInt32(RunGatePort)
	labels := map[string]string{constants.LabelManagedBy: constants.ManagedByTenantController}
	return []networkingv1.NetworkPolicy{
		{
			ObjectMeta: metav1.ObjectMeta{Name: PolicyDenyAll, Namespace: namespace, Labels: maps.Clone(labels)},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: PolicyAllowRunGate, Namespace: namespace, Labels: maps.Clone(labels)},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress: []networkingv1.NetworkPolicyEgressRule{{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{constants.KubeMetadataNameLabel: RunGateNamespace}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{labelAppName: RunGateAppName}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
				}},
			},
		},
	}
}

// Verify reads the namespace's policies and returns ErrPolicyDrift, naming each difference,
// unless they are exactly Desired. A failed read is returned as it is, for a retry.
func Verify(ctx context.Context, r client.Reader, namespace string) error {
	var list networkingv1.NetworkPolicyList
	if err := r.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list network policies of run namespace %s: %w", namespace, err)
	}
	have := make(map[string]networkingv1.NetworkPolicy, len(list.Items))
	for _, p := range list.Items {
		have[p.Name] = p
	}
	var diffs []string
	for _, want := range Desired(namespace) {
		got, ok := have[want.Name]
		delete(have, want.Name)
		switch {
		case !ok:
			diffs = append(diffs, want.Name+" is missing")
		case got.Labels[constants.LabelManagedBy] != want.Labels[constants.LabelManagedBy]:
			diffs = append(diffs, want.Name+" is not labelled as the tenant controller's")
		case !equality.Semantic.DeepEqual(got.Spec, want.Spec):
			diffs = append(diffs, want.Name+" has another spec")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(have)) {
		diffs = append(diffs, name+" is not a policy of a run namespace")
	}
	if len(diffs) > 0 {
		return fmt.Errorf("%w: namespace %s: %s", ErrPolicyDrift, namespace, strings.Join(diffs, "; "))
	}
	return nil
}

// Verifier checks run namespaces through one reader, for the run controller's Policy field.
type Verifier struct {
	Reader client.Reader
}

// Verify is Verify on the Verifier's reader.
func (v Verifier) Verify(ctx context.Context, namespace string) error {
	return Verify(ctx, v.Reader, namespace)
}
