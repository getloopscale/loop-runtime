// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// ClusterContextsEnv names the kubectl contexts of every cluster of the environment,
// separated by spaces: the policy probes journey reads pods and NetworkPolicies on each.
const ClusterContextsEnv = "LOOP_RUNTIME_DOGFOOD_CLUSTER_CONTEXTS"

// ClusterContexts are the kubectl contexts ClusterContextsEnv names.
func ClusterContexts() []string {
	return strings.Fields(os.Getenv(ClusterContextsEnv))
}

// ProbedPodUnderPolicy is a running pod that a NetworkPolicy restricts on ingress and that
// the kubelet probes over the network: the pods whose probes stop once enforcement drops the
// kubelet's connections.
type ProbedPodUnderPolicy struct {
	Namespace string
	Name      string
	Policies  []string
	Ready     bool
	// Restarts sums the restart counts of the pod's containers.
	Restarts int32
}

func (p ProbedPodUnderPolicy) String() string {
	return fmt.Sprintf("%s/%s (ready=%t, restarts=%d, policies %s)", p.Namespace, p.Name, p.Ready, p.Restarts, strings.Join(p.Policies, ","))
}

// ProbedPodsUnderPolicy returns, from the JSON of `kubectl get pods -A -o json` and
// `kubectl get networkpolicies -A -o json`, every running pod that a policy with an Ingress
// type selects and that has an HTTP, TCP or gRPC probe, sorted by namespace and name.
func ProbedPodsUnderPolicy(podsJSON, policiesJSON []byte) ([]ProbedPodUnderPolicy, error) {
	var pods corev1.PodList
	if err := json.Unmarshal(podsJSON, &pods); err != nil {
		return nil, fmt.Errorf("the pods are not JSON: %w", err)
	}
	var policies networkingv1.NetworkPolicyList
	if err := json.Unmarshal(policiesJSON, &policies); err != nil {
		return nil, fmt.Errorf("the NetworkPolicies are not JSON: %w", err)
	}

	type ingressPolicy struct {
		namespace, name string
		selector        labels.Selector
	}
	var restricting []ingressPolicy
	for _, policy := range policies.Items {
		if !restrictsIngress(policy.Spec) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			return nil, fmt.Errorf("NetworkPolicy %s/%s: %w", policy.Namespace, policy.Name, err)
		}
		restricting = append(restricting, ingressPolicy{policy.Namespace, policy.Name, selector})
	}

	var found []ProbedPodUnderPolicy
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil || pod.Spec.HostNetwork || !probedOverTheNetwork(pod.Spec) {
			continue
		}
		var names []string
		for _, policy := range restricting {
			if policy.namespace == pod.Namespace && policy.selector.Matches(labels.Set(pod.Labels)) {
				names = append(names, policy.name)
			}
		}
		if len(names) == 0 {
			continue
		}
		sort.Strings(names)
		entry := ProbedPodUnderPolicy{Namespace: pod.Namespace, Name: pod.Name, Policies: names}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady {
				entry.Ready = condition.Status == corev1.ConditionTrue
			}
		}
		for _, status := range pod.Status.ContainerStatuses {
			entry.Restarts += status.RestartCount
		}
		found = append(found, entry)
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].Namespace != found[j].Namespace {
			return found[i].Namespace < found[j].Namespace
		}
		return found[i].Name < found[j].Name
	})
	return found, nil
}

// restrictsIngress is true for a policy that limits what reaches the pods it selects: one
// whose types include Ingress, or that names no type (Kubernetes then reads Ingress).
func restrictsIngress(spec networkingv1.NetworkPolicySpec) bool {
	if len(spec.PolicyTypes) == 0 {
		return true
	}
	for _, t := range spec.PolicyTypes {
		if t == networkingv1.PolicyTypeIngress {
			return true
		}
	}
	return false
}

// probedOverTheNetwork is true when a container has a readiness, liveness or startup probe
// that the kubelet sends over the pod's network; an exec probe runs inside the container.
func probedOverTheNetwork(spec corev1.PodSpec) bool {
	for _, container := range spec.Containers {
		for _, probe := range []*corev1.Probe{container.ReadinessProbe, container.LivenessProbe, container.StartupProbe} {
			if probe != nil && (probe.HTTPGet != nil || probe.TCPSocket != nil || probe.GRPC != nil) {
				return true
			}
		}
	}
	return false
}
