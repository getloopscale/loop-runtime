// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package health decides whether a long-running component of a release is ready, by the role
// it plays (B10 in the operator deploy design). The rules start from what `kubectl rollout
// status` and kstatus read on a Deployment, and add what a release needs and they leave out:
// the workload is the one the operator created (by UID), it holds the template the operator
// applied, every pod counted belongs to the current ReplicaSet of that Deployment, and a
// server's Service sends traffic to those pods and to no other.
//
// Evaluate is a pure function of what Reader observed; nothing here reads a clock. A result
// certifies one revision only: a new revision invalidates it.
package health

import (
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

// Role is what a long-running component does, which decides what makes it ready.
type Role string

const (
	// RoleServerDirect: a server without a canary, on its first deploy or on a revision that
	// rolls its Deployment in place. Ready needs the replicas, the endpoints and the route.
	RoleServerDirect Role = "server-direct"
	// RoleWorkerReplicas: a worker with replicas. Ready needs the replicas and their probes.
	RoleWorkerReplicas Role = "worker-replicas"
)

// Status is the state of a component.
type Status string

const (
	// StatusReady: the component serves the revision as declared.
	StatusReady Status = "Ready"
	// StatusProgressing: the component is on its way to the revision.
	StatusProgressing Status = "Progressing"
	// StatusStalled: the component will not get there without a change; Reason says why.
	StatusStalled Status = "Stalled"
	// StatusUnknown: what was observed cannot decide; nothing that depends on the component's
	// health may be decided on it.
	StatusUnknown Status = "Unknown"
)

// Reason is why a component is in its status.
type Reason string

const (
	ReasonReady                 Reason = "Ready"
	ReasonWorkloadNotFound      Reason = "WorkloadNotFound"
	ReasonWorkloadReplaced      Reason = "WorkloadReplaced"
	ReasonGenerationNotObserved Reason = "GenerationNotObserved"
	ReasonTemplateNotApplied    Reason = "TemplateNotApplied"
	ReasonProgressDeadline      Reason = "ProgressDeadlineExceeded"
	ReasonReplicasNotUpdated    Reason = "ReplicasNotUpdated"
	ReasonOldReplicasPending    Reason = "OldReplicasPending"
	ReasonReplicasNotReady      Reason = "ReplicasNotReady"
	ReasonReplicasNotAvailable  Reason = "ReplicasNotAvailable"
	ReasonScaleOutsideRole      Reason = "ScaleOutsideRole"
	ReasonCurrentPodsUnknown    Reason = "CurrentPodsUnknown"
	ReasonServiceNotFound       Reason = "ServiceNotFound"
	ReasonServiceReplaced       Reason = "ServiceReplaced"
	ReasonEndpointsNotReady     Reason = "EndpointsNotReady"
	ReasonEndpointsServeOldPods Reason = "EndpointsServeOtherPods"
	ReasonRouteNotProven        Reason = "RouteNotProven"
	ReasonChangedDuringReading  Reason = "ChangedDuringReading"
	ReasonUnsupportedRole       Reason = "UnsupportedRole"
	ReasonUnreadableWorkload    Reason = "UnreadableWorkload"
)

// Expectation is what the operator knows of the component it applied for a revision.
type Expectation struct {
	Role     Role
	Revision int64
	// DeploymentUID and ServiceUID are the UIDs the operator's apply created or found: an
	// object of the same name with another UID is not the component.
	DeploymentUID types.UID
	ServiceUID    types.UID
}

// Evidence is what Reader found by asking the API server, beyond the objects themselves.
type Evidence struct {
	// TemplateApplied: a server-side dry-run apply of the operator's Deployment changes
	// nothing in it, so the live object holds the template the operator applied.
	TemplateApplied bool
	// RouteProven: the route proof of B27 certified this workload for the revision. It is
	// produced by the route prover, not here.
	RouteProven bool
}

// Observation is what Reader read of one component, at one point.
type Observation struct {
	Deployment     *appsv1.Deployment
	ReplicaSets    []appsv1.ReplicaSet
	Pods           []corev1.Pod
	Service        *corev1.Service
	EndpointSlices []discoveryv1.EndpointSlice
	Evidence       Evidence
	// Stable: the Deployment kept its resourceVersion from the first read to the last, so the
	// observation is of one state (the scale included).
	Stable bool
}

// Result is the health of one component for one revision.
type Result struct {
	Role               Role
	Revision           int64
	Status             Status
	Reason             Reason
	Message            string
	ObservedGeneration int64
}

// Certifies says whether r makes the component ready for revision: a result of another
// revision certifies nothing.
func (r Result) Certifies(revision int64) bool {
	return r.Status == StatusReady && r.Revision == revision
}

// CertifiesAll says whether every component's result makes it ready for revision. A revision
// with no long-running component is not certified here: it has states of its own.
func CertifiesAll(results []Result, revision int64) bool {
	if len(results) == 0 {
		return false
	}
	for _, r := range results {
		if !r.Certifies(revision) {
			return false
		}
	}
	return true
}

// Evaluate decides the health of the component from what was observed.
func Evaluate(exp Expectation, obs Observation) Result {
	res := Result{Role: exp.Role, Revision: exp.Revision}
	set := func(s Status, reason Reason, format string, args ...any) Result {
		res.Status, res.Reason, res.Message = s, reason, fmt.Sprintf(format, args...)
		return res
	}
	if exp.Role != RoleServerDirect && exp.Role != RoleWorkerReplicas {
		return set(StatusUnknown, ReasonUnsupportedRole, "role %q has no rule here", exp.Role)
	}
	dep := obs.Deployment
	if dep == nil {
		return set(StatusUnknown, ReasonWorkloadNotFound, "the Deployment is not there")
	}
	res.ObservedGeneration = dep.Status.ObservedGeneration
	if dep.UID != exp.DeploymentUID {
		return set(StatusUnknown, ReasonWorkloadReplaced, "Deployment %s has UID %s, not %s", dep.Name, dep.UID, exp.DeploymentUID)
	}
	if !obs.Stable {
		return set(StatusUnknown, ReasonChangedDuringReading, "Deployment %s changed while it was read", dep.Name)
	}
	if dep.Status.ObservedGeneration < dep.Generation {
		return set(StatusProgressing, ReasonGenerationNotObserved, "the Deployment controller observed generation %d of %d", dep.Status.ObservedGeneration, dep.Generation)
	}
	if !obs.Evidence.TemplateApplied {
		return set(StatusProgressing, ReasonTemplateNotApplied, "Deployment %s does not hold the template the operator applied", dep.Name)
	}
	if stalled, msg, err := progressDeadline(dep); err != nil {
		return set(StatusUnknown, ReasonUnreadableWorkload, "%v", err)
	} else if stalled {
		return set(StatusStalled, ReasonProgressDeadline, "%s", msg)
	}
	// The desired scale is the effective one: what the Deployment says now, whoever wrote it
	// (the release, the HPA, KEDA). Zero is another role's state (worker or HTTP at zero, pause).
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	if desired == 0 {
		return set(StatusUnknown, ReasonScaleOutsideRole, "Deployment %s is at zero replicas, which role %s does not certify", dep.Name, exp.Role)
	}
	st := dep.Status
	switch {
	case st.UpdatedReplicas < desired:
		return set(StatusProgressing, ReasonReplicasNotUpdated, "%d of %d replicas run the current template", st.UpdatedReplicas, desired)
	case st.Replicas > st.UpdatedReplicas:
		return set(StatusProgressing, ReasonOldReplicasPending, "%d replicas of an older template are still there", st.Replicas-st.UpdatedReplicas)
	case st.ReadyReplicas < desired:
		return set(StatusProgressing, ReasonReplicasNotReady, "%d of %d replicas are ready", st.ReadyReplicas, desired)
	case st.AvailableReplicas < desired:
		return set(StatusProgressing, ReasonReplicasNotAvailable, "%d of %d replicas are available", st.AvailableReplicas, desired)
	}
	current, ok := currentReplicaSet(dep, obs.ReplicaSets)
	if !ok {
		return set(StatusUnknown, ReasonCurrentPodsUnknown, "no ReplicaSet of Deployment %s is at its revision %q", dep.Name, dep.Annotations[revisionAnnotation])
	}
	ready := readyPodsOf(current, obs.Pods)
	if int32(len(ready)) < desired {
		return set(StatusProgressing, ReasonReplicasNotReady, "%d of %d pods of ReplicaSet %s are ready", len(ready), desired, current.Name)
	}
	if exp.Role == RoleServerDirect {
		if r, ok := serviceServes(exp, obs, ready, desired, set); !ok {
			return r
		}
		if !obs.Evidence.RouteProven {
			return set(StatusProgressing, ReasonRouteNotProven, "the route to Deployment %s is not proven for revision %d", dep.Name, exp.Revision)
		}
	}
	return set(StatusReady, ReasonReady, "%d replicas of the current template are ready", desired)
}

// progressDeadline reads the Deployment controller's own verdict through kstatus: a rollout
// past spec.progressDeadlineSeconds is Failed there, with the controller's reason.
func progressDeadline(dep *appsv1.Deployment) (bool, string, error) {
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(dep)
	if err != nil {
		return false, "", fmt.Errorf("convert Deployment %s: %w", dep.Name, err)
	}
	u := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment"}
	for k, v := range obj {
		if k != "apiVersion" && k != "kind" {
			u[k] = v
		}
	}
	res, err := status.Compute(&unstructured.Unstructured{Object: u})
	if err != nil {
		return false, "", fmt.Errorf("compute the status of Deployment %s: %w", dep.Name, err)
	}
	return res.Status == status.FailedStatus, res.Message, nil
}

// revisionAnnotation is the revision the Deployment controller stamps on a Deployment and on
// the ReplicaSet of each of its templates.
const revisionAnnotation = "deployment.kubernetes.io/revision"

// currentReplicaSet is the ReplicaSet the Deployment controls at its current revision.
func currentReplicaSet(dep *appsv1.Deployment, sets []appsv1.ReplicaSet) (appsv1.ReplicaSet, bool) {
	rev := dep.Annotations[revisionAnnotation]
	if rev == "" {
		return appsv1.ReplicaSet{}, false
	}
	for _, rs := range sets {
		if controlledBy(rs.OwnerReferences, dep.UID) && rs.Annotations[revisionAnnotation] == rev {
			return rs, true
		}
	}
	return appsv1.ReplicaSet{}, false
}

func controlledBy(refs []metav1.OwnerReference, uid types.UID) bool {
	for _, ref := range refs {
		if ref.Controller != nil && *ref.Controller && ref.UID == uid {
			return true
		}
	}
	return false
}

// readyPodsOf returns the UIDs of the ready, not deleted pods the ReplicaSet controls.
func readyPodsOf(rs appsv1.ReplicaSet, pods []corev1.Pod) []types.UID {
	var ready []types.UID
	for _, p := range pods {
		if !controlledBy(p.OwnerReferences, rs.UID) || p.DeletionTimestamp != nil {
			continue
		}
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				ready = append(ready, p.UID)
				break
			}
		}
	}
	return ready
}

// serviceServes checks that the server's Service routes to the ready pods of the current
// ReplicaSet and to no other pod: an older pod still behind the Service would answer for a
// revision it does not run.
func serviceServes(exp Expectation, obs Observation, ready []types.UID, desired int32, set func(Status, Reason, string, ...any) Result) (Result, bool) {
	svc := obs.Service
	if svc == nil {
		return set(StatusUnknown, ReasonServiceNotFound, "the Service is not there"), false
	}
	if svc.UID != exp.ServiceUID {
		return set(StatusUnknown, ReasonServiceReplaced, "Service %s has UID %s, not %s", svc.Name, svc.UID, exp.ServiceUID), false
	}
	var serving []types.UID
	for _, slice := range obs.EndpointSlices {
		if slice.Labels[discoveryv1.LabelServiceName] != svc.Name || !controlledBy(slice.OwnerReferences, svc.UID) {
			continue
		}
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready == nil || !*ep.Conditions.Ready {
				continue
			}
			if ep.TargetRef == nil || ep.TargetRef.Kind != "Pod" || !slices.Contains(ready, ep.TargetRef.UID) {
				name := "an endpoint without a pod"
				if ep.TargetRef != nil {
					name = ep.TargetRef.Kind + " " + ep.TargetRef.Name
				}
				return set(StatusProgressing, ReasonEndpointsServeOldPods, "Service %s routes to %s, not a ready pod of the current template", svc.Name, name), false
			}
			if !slices.Contains(serving, ep.TargetRef.UID) {
				serving = append(serving, ep.TargetRef.UID)
			}
		}
	}
	if int32(len(serving)) < desired {
		return set(StatusProgressing, ReasonEndpointsNotReady, "Service %s routes to %d of %d ready pods", svc.Name, len(serving), desired), false
	}
	return Result{}, true
}
