// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package health decides whether a long-running component of a release is ready, by the role
// it plays (B10 in the operator deploy design). The rules start from what `kubectl rollout
// status`, kstatus and the Deployment controller's own completeness check read on a
// Deployment, and add what a release needs and they leave out: the workload is the one the
// operator created (by UID), it holds the template the operator applied for this release,
// every pod that runs belongs to the Deployment's current template, and a server's Service
// sends traffic to those pods and to no other, as kube-proxy reads its EndpointSlices.
//
// Evaluate is a pure function of what Reader observed; nothing here reads a clock. A result
// certifies one component for one release only: a new release invalidates it.
package health

import (
	"fmt"
	"slices"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

// Role is what a long-running component does, which decides what makes it ready.
type Role string

const (
	// RoleServerDirect: a server without a canary, on its first deploy or on a release that
	// rolls its Deployment in place. Ready needs the replicas, the endpoints and the route.
	RoleServerDirect Role = "server-direct"
	// RoleWorkerReplicas: a worker with replicas. Ready needs the replicas and their probes.
	RoleWorkerReplicas Role = "worker-replicas"
)

// Release names one release of an environment: revisions only grow within an epoch
// (EnvironmentReleaseSpec), so the pair is what no later release reuses.
type Release struct {
	Epoch    int64
	Revision int64
}

func (r Release) valid() bool { return r.Epoch > 0 && r.Revision > 0 }

func (r Release) String() string { return fmt.Sprintf("epoch %d revision %d", r.Epoch, r.Revision) }

// Status is the state of a component.
type Status string

const (
	// StatusReady: the component serves the release as declared.
	StatusReady Status = "Ready"
	// StatusProgressing: the component is on its way to the release.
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
	ReasonReady                     Reason = "Ready"
	ReasonUnsupportedRole           Reason = "UnsupportedRole"
	ReasonInvalidExpectation        Reason = "InvalidExpectation"
	ReasonWorkloadNotFound          Reason = "WorkloadNotFound"
	ReasonWorkloadReplaced          Reason = "WorkloadReplaced"
	ReasonWorkloadDeleting          Reason = "WorkloadDeleting"
	ReasonChangedDuringReading      Reason = "ChangedDuringReading"
	ReasonGenerationNotObserved     Reason = "GenerationNotObserved"
	ReasonGenerationAhead           Reason = "GenerationAhead"
	ReasonTemplateNotApplied        Reason = "TemplateNotApplied"
	ReasonUnreadableWorkload        Reason = "UnreadableWorkload"
	ReasonProgressDeadline          Reason = "ProgressDeadlineExceeded"
	ReasonScaleOutsideRole          Reason = "ScaleOutsideRole"
	ReasonScaleBelowRelease         Reason = "ScaleBelowRelease"
	ReasonReplicasNotUpdated        Reason = "ReplicasNotUpdated"
	ReasonOldReplicasPending        Reason = "OldReplicasPending"
	ReasonReplicasNotConverged      Reason = "ReplicasNotConverged"
	ReasonReplicasNotReady          Reason = "ReplicasNotReady"
	ReasonReplicasNotAvailable      Reason = "ReplicasNotAvailable"
	ReasonCurrentReplicaSetNotFound Reason = "CurrentReplicaSetNotFound"
	ReasonPodsNotOfTemplate         Reason = "PodsNotOfTemplate"
	ReasonServiceNotFound           Reason = "ServiceNotFound"
	ReasonServiceReplaced           Reason = "ServiceReplaced"
	ReasonServiceDeleting           Reason = "ServiceDeleting"
	ReasonEndpointsServeOtherPods   Reason = "EndpointsServeOtherPods"
	ReasonEndpointsNotReady         Reason = "EndpointsNotReady"
	ReasonRouteNotProven            Reason = "RouteNotProven"
)

// Expectation is what the operator knows of the component it applied for a release.
type Expectation struct {
	// Component is the component's name in the release.
	Component string
	Role      Role
	Release   Release
	// MinReplicas is the capacity the release requires: its manual replica count, or the
	// floor of its autoscaler once the scale chain certified it (scalebounds.CertifyFloor).
	// The Deployment's scale may be above it, never below.
	MinReplicas int32
	// DeploymentUID and ServiceUID are the UIDs the operator's apply created or found: an
	// object of the same name with another UID is not the component.
	DeploymentUID types.UID
	ServiceUID    types.UID
}

// Evidence is what was proven about the component beyond its objects, each for the release
// it was proven for: evidence of another release proves nothing about this one.
type Evidence struct {
	// TemplateApplied is the release whose Deployment a server-side dry-run apply, by the
	// operator's field manager, found nothing to change in.
	TemplateApplied Release
	// RouteProven is the release the route proof of B27 certified this workload for. It is
	// produced by the route prover, not here.
	RouteProven Release
}

// Observation is what Reader read of one component.
type Observation struct {
	Deployment     *appsv1.Deployment
	ReplicaSets    []appsv1.ReplicaSet
	Pods           []corev1.Pod
	Service        *corev1.Service
	EndpointSlices []discoveryv1.EndpointSlice
	Evidence       Evidence
	// Stable: a second read of every object found each one at the version of the first, and
	// no object came or went, so the observation is of one state of the cluster.
	Stable bool
}

// Result is the health of one component for one release.
type Result struct {
	Component          string
	Role               Role
	Release            Release
	Status             Status
	Reason             Reason
	Message            string
	ObservedGeneration int64
}

// Certifies says whether r makes component ready for release: a result of another component
// or another release certifies nothing.
func (r Result) Certifies(component string, release Release) bool {
	return r.Status == StatusReady && r.Component == component && r.Release == release && release.valid()
}

// CertifiesAll says whether the release is ready: every component it declares has one result
// that certifies it, and there is no result of a component it does not declare. A release
// with no long-running component is not certified here: it has states of its own.
func CertifiesAll(components []string, results []Result, release Release) bool {
	if len(components) == 0 || len(results) != len(components) {
		return false
	}
	seen := map[string]bool{}
	for _, r := range results {
		if seen[r.Component] || !slices.Contains(components, r.Component) || !r.Certifies(r.Component, release) {
			return false
		}
		seen[r.Component] = true
	}
	return true
}

// Evaluate decides the health of the component from what was observed.
func Evaluate(exp Expectation, obs Observation) Result {
	res := Result{Component: exp.Component, Role: exp.Role, Release: exp.Release}
	set := func(s Status, reason Reason, format string, args ...any) Result {
		res.Status, res.Reason, res.Message = s, reason, fmt.Sprintf(format, args...)
		return res
	}
	if exp.Role != RoleServerDirect && exp.Role != RoleWorkerReplicas {
		return set(StatusUnknown, ReasonUnsupportedRole, "role %q has no rule here", exp.Role)
	}
	if exp.Component == "" || !exp.Release.valid() || exp.MinReplicas < 1 {
		return set(StatusUnknown, ReasonInvalidExpectation, "the expectation needs a component, a release and at least one required replica")
	}
	dep := obs.Deployment
	if dep == nil {
		return set(StatusUnknown, ReasonWorkloadNotFound, "the Deployment is not there")
	}
	res.ObservedGeneration = dep.Status.ObservedGeneration
	if dep.UID != exp.DeploymentUID {
		return set(StatusUnknown, ReasonWorkloadReplaced, "Deployment %s has UID %s, not %s", dep.Name, dep.UID, exp.DeploymentUID)
	}
	if dep.DeletionTimestamp != nil {
		return set(StatusUnknown, ReasonWorkloadDeleting, "Deployment %s is being deleted", dep.Name)
	}
	if !obs.Stable {
		return set(StatusUnknown, ReasonChangedDuringReading, "the objects of %s changed while they were read", exp.Component)
	}
	switch {
	case dep.Status.ObservedGeneration < dep.Generation:
		return set(StatusProgressing, ReasonGenerationNotObserved, "the Deployment controller observed generation %d of %d", dep.Status.ObservedGeneration, dep.Generation)
	case dep.Status.ObservedGeneration > dep.Generation:
		return set(StatusUnknown, ReasonGenerationAhead, "the Deployment controller observed generation %d of %d", dep.Status.ObservedGeneration, dep.Generation)
	}
	if obs.Evidence.TemplateApplied != exp.Release {
		return set(StatusProgressing, ReasonTemplateNotApplied, "Deployment %s does not hold the template the operator applied for %s", dep.Name, exp.Release)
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
	if desired < exp.MinReplicas {
		return set(StatusProgressing, ReasonScaleBelowRelease, "Deployment %s is at %d replicas, below the %d the release requires", dep.Name, desired, exp.MinReplicas)
	}
	// The Deployment controller's own completeness check (DeploymentComplete) asks for
	// equality, so a scale down in progress is not complete either.
	st := dep.Status
	switch {
	case st.UpdatedReplicas < desired:
		return set(StatusProgressing, ReasonReplicasNotUpdated, "%d of %d replicas run the current template", st.UpdatedReplicas, desired)
	case st.Replicas > st.UpdatedReplicas:
		return set(StatusProgressing, ReasonOldReplicasPending, "%d replicas of an older template are still there", st.Replicas-st.UpdatedReplicas)
	case st.UpdatedReplicas != desired || st.Replicas != desired:
		return set(StatusProgressing, ReasonReplicasNotConverged, "%d replicas for a scale of %d", st.Replicas, desired)
	case st.ReadyReplicas < desired:
		return set(StatusProgressing, ReasonReplicasNotReady, "%d of %d replicas are ready", st.ReadyReplicas, desired)
	case st.AvailableReplicas < desired:
		return set(StatusProgressing, ReasonReplicasNotAvailable, "%d of %d replicas are available", st.AvailableReplicas, desired)
	}
	current, ok := currentReplicaSet(dep, obs.ReplicaSets)
	if !ok {
		return set(StatusProgressing, ReasonCurrentReplicaSetNotFound, "no ReplicaSet of Deployment %s has its template", dep.Name)
	}
	if current.DeletionTimestamp != nil {
		return set(StatusUnknown, ReasonWorkloadDeleting, "ReplicaSet %s is being deleted", current.Name)
	}
	pods, r, done := podsOf(dep, current, obs.ReplicaSets, obs.Pods, desired, set)
	if done {
		return r
	}
	if exp.Role == RoleServerDirect {
		if r, ok := serviceServes(exp, obs, pods, set); !ok {
			return r
		}
		if obs.Evidence.RouteProven != exp.Release {
			return set(StatusProgressing, ReasonRouteNotProven, "the route to Deployment %s is not proven for %s", dep.Name, exp.Release)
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
	obj["apiVersion"], obj["kind"] = "apps/v1", "Deployment"
	res, err := status.Compute(&unstructured.Unstructured{Object: obj})
	if err != nil {
		return false, "", fmt.Errorf("compute the status of Deployment %s: %w", dep.Name, err)
	}
	return res.Status == status.FailedStatus, res.Message, nil
}

// currentReplicaSet is the ReplicaSet the Deployment controller treats as the Deployment's
// new one (FindNewReplicaSet): among those the Deployment controls, the oldest whose
// template equals the Deployment's but for the pod-template-hash label. The revision
// annotation is not used: it is copied, and it does not say which template a ReplicaSet holds.
func currentReplicaSet(dep *appsv1.Deployment, sets []appsv1.ReplicaSet) (appsv1.ReplicaSet, bool) {
	owned := make([]appsv1.ReplicaSet, 0, len(sets))
	for _, rs := range sets {
		if controlledBy(rs.OwnerReferences, dep.UID) {
			owned = append(owned, rs)
		}
	}
	sort.SliceStable(owned, func(i, j int) bool {
		a, b := owned[i].CreationTimestamp, owned[j].CreationTimestamp
		if a.Equal(&b) {
			return owned[i].Name < owned[j].Name
		}
		return a.Before(&b)
	})
	for _, rs := range owned {
		if equalIgnoreHash(rs.Spec.Template, dep.Spec.Template) {
			return rs, true
		}
	}
	return appsv1.ReplicaSet{}, false
}

// equalIgnoreHash is the Deployment controller's EqualIgnoreHash.
func equalIgnoreHash(a, b corev1.PodTemplateSpec) bool {
	a, b = *a.DeepCopy(), *b.DeepCopy()
	delete(a.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	delete(b.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	return apiequality.Semantic.DeepEqual(a, b)
}

func controlledBy(refs []metav1.OwnerReference, uid types.UID) bool {
	ref := metav1.GetControllerOfNoCopy(&metav1.ObjectMeta{OwnerReferences: refs})
	return ref != nil && ref.UID == uid
}

// podsOf checks the pods themselves, not the controller's counts of them: exactly desired
// pods of the current template, all ready, and no other pod of the Deployment still running,
// even one being deleted (a worker in its grace period still takes work). It returns the
// ready pods of the current template.
func podsOf(dep *appsv1.Deployment, current appsv1.ReplicaSet, sets []appsv1.ReplicaSet, pods []corev1.Pod, desired int32,
	set func(Status, Reason, string, ...any) Result) (map[types.UID]corev1.Pod, Result, bool) {
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return nil, set(StatusUnknown, ReasonUnreadableWorkload, "the selector of Deployment %s: %v", dep.Name, err), true
	}
	hash := current.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	ready := map[types.UID]corev1.Pod{}
	running := 0
	for _, p := range pods {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if !controlledBy(p.OwnerReferences, current.UID) {
			if ofDeployment(p, dep, sets, selector) {
				return nil, set(StatusProgressing, ReasonOldReplicasPending, "pod %s of Deployment %s is not of its current template and still runs", p.Name, dep.Name), true
			}
			continue
		}
		if p.DeletionTimestamp != nil {
			continue
		}
		if p.Labels[appsv1.DefaultDeploymentUniqueLabelKey] != hash || !sameImages(p.Spec, current.Spec.Template.Spec) {
			return nil, set(StatusProgressing, ReasonPodsNotOfTemplate, "pod %s of ReplicaSet %s does not run its template", p.Name, current.Name), true
		}
		running++
		if podReady(p) {
			ready[p.UID] = p
		}
	}
	switch {
	case int32(running) > desired:
		return nil, set(StatusProgressing, ReasonReplicasNotConverged, "%d pods of ReplicaSet %s for a scale of %d", running, current.Name, desired), true
	case int32(len(ready)) < desired:
		return nil, set(StatusProgressing, ReasonReplicasNotReady, "%d of %d pods of ReplicaSet %s are ready", len(ready), desired, current.Name), true
	}
	return ready, Result{}, false
}

// ofDeployment: the pod is controlled by a ReplicaSet of the Deployment, or the Deployment
// selects it.
func ofDeployment(p corev1.Pod, dep *appsv1.Deployment, sets []appsv1.ReplicaSet, selector labels.Selector) bool {
	if selector.Matches(labels.Set(p.Labels)) {
		return true
	}
	for _, rs := range sets {
		if controlledBy(rs.OwnerReferences, dep.UID) && controlledBy(p.OwnerReferences, rs.UID) {
			return true
		}
	}
	return false
}

// sameImages: every container of the template runs in the pod with the template's image,
// and the pod has no other container. A pod the ReplicaSet adopted with its labels but
// another image does not run the template.
func sameImages(pod, tmpl corev1.PodSpec) bool {
	if len(pod.Containers) != len(tmpl.Containers) {
		return false
	}
	for _, c := range tmpl.Containers {
		i := slices.IndexFunc(pod.Containers, func(p corev1.Container) bool { return p.Name == c.Name })
		if i < 0 || pod.Containers[i].Image != c.Image {
			return false
		}
	}
	return true
}

func podReady(p corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// serviceServes checks the server's Service as kube-proxy reads it: every EndpointSlice
// labelled with the Service's name counts, whoever owns it. An endpoint that may take
// traffic (ready, where an absent ready means ready, or serving while it terminates, which
// kube-proxy falls back to) must be a ready pod of the current template at one of its
// addresses; and in each address family of the Service, each of those pods must be behind
// the Service on every port the Service declares.
func serviceServes(exp Expectation, obs Observation, pods map[types.UID]corev1.Pod, set func(Status, Reason, string, ...any) Result) (Result, bool) {
	svc := obs.Service
	switch {
	case svc == nil:
		return set(StatusUnknown, ReasonServiceNotFound, "the Service is not there"), false
	case svc.UID != exp.ServiceUID:
		return set(StatusUnknown, ReasonServiceReplaced, "Service %s has UID %s, not %s", svc.Name, svc.UID, exp.ServiceUID), false
	case svc.DeletionTimestamp != nil:
		return set(StatusUnknown, ReasonServiceDeleting, "Service %s is being deleted", svc.Name), false
	}
	families := []discoveryv1.AddressType{discoveryv1.AddressTypeIPv4}
	if len(svc.Spec.IPFamilies) > 0 {
		families = families[:0]
		for _, f := range svc.Spec.IPFamilies {
			families = append(families, discoveryv1.AddressType(f))
		}
	}
	serving := map[discoveryv1.AddressType]map[types.UID]bool{}
	for _, slice := range obs.EndpointSlices {
		if slice.Labels[discoveryv1.LabelServiceName] != svc.Name {
			continue
		}
		complete := hasPorts(slice, svc)
		for _, ep := range slice.Endpoints {
			if !takesTraffic(ep) {
				continue
			}
			var p corev1.Pod
			ok := ep.TargetRef != nil && ep.TargetRef.Kind == "Pod"
			if ok {
				p, ok = pods[ep.TargetRef.UID]
			}
			if !ok || !atPodAddress(ep, p) {
				return set(StatusProgressing, ReasonEndpointsServeOtherPods, "Service %s routes to %s, not a ready pod of the current template", svc.Name, endpointName(ep)), false
			}
			if complete && readyEndpoint(ep) {
				if serving[slice.AddressType] == nil {
					serving[slice.AddressType] = map[types.UID]bool{}
				}
				serving[slice.AddressType][p.UID] = true
			}
		}
	}
	for _, f := range families {
		if len(serving[f]) < len(pods) {
			return set(StatusProgressing, ReasonEndpointsNotReady, "Service %s routes to %d of %d ready pods over %s on all its ports", svc.Name, len(serving[f]), len(pods), f), false
		}
	}
	return Result{}, true
}

// readyEndpoint: an absent ready condition means ready (EndpointConditions).
func readyEndpoint(ep discoveryv1.Endpoint) bool {
	return ep.Conditions.Ready == nil || *ep.Conditions.Ready
}

// takesTraffic: ready, or serving while it terminates, which kube-proxy routes to when a
// node has no ready endpoint left.
func takesTraffic(ep discoveryv1.Endpoint) bool {
	return readyEndpoint(ep) || (ep.Conditions.Serving != nil && *ep.Conditions.Serving)
}

func atPodAddress(ep discoveryv1.Endpoint, p corev1.Pod) bool {
	for _, a := range ep.Addresses {
		for _, ip := range p.Status.PodIPs {
			if ip.IP == a {
				return true
			}
		}
	}
	return false
}

// hasPorts: the slice names every port of the Service with a number; a named target port no
// pod declares leaves it out, and kube-proxy has nowhere to send that port.
func hasPorts(slice discoveryv1.EndpointSlice, svc *corev1.Service) bool {
	for _, sp := range svc.Spec.Ports {
		if !slices.ContainsFunc(slice.Ports, func(p discoveryv1.EndpointPort) bool {
			return p.Name != nil && *p.Name == sp.Name && p.Port != nil
		}) {
			return false
		}
	}
	return true
}

func endpointName(ep discoveryv1.Endpoint) string {
	if ep.TargetRef == nil {
		return fmt.Sprintf("%v, an endpoint without a pod", ep.Addresses)
	}
	return fmt.Sprintf("%s %s at %v", ep.TargetRef.Kind, ep.TargetRef.Name, ep.Addresses)
}
