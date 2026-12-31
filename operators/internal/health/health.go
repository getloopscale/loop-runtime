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
	"math"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/endpointslice"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"

	"github.com/getloopscale/loop-runtime/operators/third_party/kubernetes/deploymentutil"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Role is what a long-running component does, which decides what makes it ready.
type Role string

const (
	// RoleServerDirect: a server without a canary, on its first deploy or on a release that
	// rolls its Deployment in place. Ready needs the replicas, the endpoints and the route.
	RoleServerDirect Role = "server-direct"
	// RoleWorkerReplicas: a worker with replicas. Ready needs the replicas and their probes.
	RoleWorkerReplicas Role = "worker-replicas"
	// RoleServerCanary: a server promoted by a canary. Ready needs the canary's terminal step
	// certified; Evaluate has no rule for it.
	RoleServerCanary Role = "server-canary"
	// RoleServerAtZero: a server that scales to zero behind the interceptor (B28). Evaluate
	// has no rule for it.
	RoleServerAtZero Role = "server-at-zero"
	// RoleWorkerAtZero: a worker whose floor is zero (B28). Evaluate has no rule for it.
	RoleWorkerAtZero Role = "worker-at-zero"
)

// Release names one release of one environment: revisions only grow within an epoch
// (EnvironmentReleaseSpec), so the environment, epoch and revision are what no later release
// reuses. Environment is the environment's UID (EnvironmentIdentity.EnvironmentUID): the same
// epoch and revision of another environment is another release.
type Release struct {
	Environment string
	Epoch       int64
	Revision    int64
}

func (r Release) valid() bool { return r.Environment != "" && r.Epoch > 0 && r.Revision > 0 }

func (r Release) String() string {
	return fmt.Sprintf("environment %s epoch %d revision %d", r.Environment, r.Epoch, r.Revision)
}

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
	// StatusPaused: the revision pauses the component and the pause is certified: no pod of
	// it runs, the autoscaler holds it at zero and its routes lead to the paused responder. It
	// is the state the revision declares, not a degradation: a paused component certifies its
	// revision as a Ready one does.
	StatusPaused Status = cellapi.ComponentStatePaused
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
	ReasonWorkloadPaused            Reason = "WorkloadPaused"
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
	ReasonServiceWithoutPorts       Reason = "ServiceWithoutPorts"
	ReasonServiceNotProxied         Reason = "ServiceNotProxied"
	ReasonEndpointsServeOtherPods   Reason = "EndpointsServeOtherPods"
	ReasonEndpointsNotReady         Reason = "EndpointsNotReady"
	ReasonRouteNotProven            Reason = "RouteNotProven"
	// ReasonPaused: the pause of the component is certified (StatusPaused).
	ReasonPaused Reason = cellapi.ComponentReasonPaused
	// ReasonPauseNotCertified: the revision pauses the component and the scale chain has not
	// certified the pause yet (scalebounds.Chain.CertifyPause).
	ReasonPauseNotCertified Reason = "PauseNotCertified"
	// ReasonPausedPodsRemain: the pause is certified and a pod of the Deployment still runs.
	ReasonPausedPodsRemain Reason = "PausedPodsRemain"
	// ReasonRouteNotPaused: the revision pauses the component and a route of it does not lead
	// to the paused responder alone.
	ReasonRouteNotPaused Reason = "RouteNotPaused"
	// ReasonFloorNotCertified: the scale chain has not certified the floor of the component's
	// ScaledObject yet (scalebounds.Chain.CertifyFloor), so its capacity is not known to hold.
	ReasonFloorNotCertified Reason = "FloorNotCertified"
	// ReasonScaleChainUnconfigured: the component is scaled by a ScaledObject and the operator
	// has no scale chain to certify its pause or its floor with.
	ReasonScaleChainUnconfigured Reason = "ScaleChainUnconfigured"
)

// Expectation is what the operator knows of the component it applied for a release.
type Expectation struct {
	// Component is the component's name in the release.
	Component string
	Role      Role
	Release   Release
	// MinReplicas is the capacity the release requires: its manual replica count, or the
	// floor of its autoscaler once the scale chain certified it (scalebounds.CertifyFloor),
	// which may be zero. The Deployment's scale may be above it, never below, and is never
	// zero here: a component at zero is another role's state.
	MinReplicas int32
	// DeploymentUID and ServiceUID are the UIDs the operator's apply created or found: an
	// object of the same name with another UID is not the component.
	DeploymentUID types.UID
	ServiceUID    types.UID
	// RouteDigest identifies the route the release publishes to a server (B27): hostname,
	// TLS, rules, middlewares, destination and port. Required for a server.
	RouteDigest string
}

// RouteProof is what the route prover of B27 certified: a request with the customer's host
// reached, for one release and one component, the workload and the Service the operator
// applied, through the route of the digest it found published. A proof of another component,
// workload, Service or route proves nothing about this one.
type RouteProof struct {
	Release       Release
	Component     string
	DeploymentUID types.UID
	ServiceUID    types.UID
	RouteDigest   string
}

// Evidence is what was proven about the component beyond its objects, each for the release
// it was proven for: evidence of another release proves nothing about this one.
type Evidence struct {
	// TemplateApplied is the release whose Deployment a server-side dry-run apply, by the
	// operator's field manager, found nothing to change in.
	TemplateApplied Release
	// RouteProven is what the route proof of B27 certified. It is produced by the route
	// prover, not here.
	RouteProven RouteProof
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
	if exp.Component == "" || !exp.Release.valid() || exp.MinReplicas < 0 || (exp.Role == RoleServerDirect && exp.RouteDigest == "") {
		return set(StatusUnknown, ReasonInvalidExpectation, "the expectation needs a component, a release of an environment, a replica floor of zero or more and, for a server, the digest of its route")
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
	// A paused Deployment takes no new template until someone resumes it, whatever its counts
	// say; Argo CD reports it Suspended (gitops-engine pkg/health).
	if dep.Spec.Paused {
		return set(StatusStalled, ReasonWorkloadPaused, "Deployment %s is paused", dep.Name)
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
		if obs.Evidence.RouteProven != (RouteProof{Release: exp.Release, Component: exp.Component, DeploymentUID: exp.DeploymentUID,
			ServiceUID: exp.ServiceUID, RouteDigest: exp.RouteDigest}) {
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
// new one, chosen by the controller's own FindNewReplicaSet among those the Deployment
// controls: the oldest whose template equals the Deployment's but for the pod-template-hash
// label. The revision annotation is not used: it is copied, and it does not say which template
// a ReplicaSet holds.
func currentReplicaSet(dep *appsv1.Deployment, sets []appsv1.ReplicaSet) (appsv1.ReplicaSet, bool) {
	owned := make([]*appsv1.ReplicaSet, 0, len(sets))
	for i := range sets {
		if controlledBy(sets[i].OwnerReferences, dep.UID) {
			owned = append(owned, &sets[i])
		}
	}
	if rs := deploymentutil.FindNewReplicaSet(dep, owned); rs != nil {
		return *rs, true
	}
	return appsv1.ReplicaSet{}, false
}

func controlledBy(refs []metav1.OwnerReference, uid types.UID) bool {
	ref := metav1.GetControllerOfNoCopy(&metav1.ObjectMeta{OwnerReferences: refs})
	return ref != nil && ref.UID == uid
}

// podsOf checks the pods themselves, not the controller's counts of them: exactly desired
// pods of the current template, all ready, and no other pod of the Deployment still running,
// even one being deleted (a worker in its grace period still takes work, whichever
// ReplicaSet it is of). It returns the ready pods of the current template.
func podsOf(dep *appsv1.Deployment, current appsv1.ReplicaSet, sets []appsv1.ReplicaSet, pods []corev1.Pod, desired int32,
	set func(Status, Reason, string, ...any) Result) (map[types.UID]corev1.Pod, Result, bool) {
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return nil, set(StatusUnknown, ReasonUnreadableWorkload, "the selector of Deployment %s: %v", dep.Name, err), true
	}
	hash := current.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	ready := map[types.UID]corev1.Pod{}
	running := 0
	pulled := map[string]string{}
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
		if p.Labels[appsv1.DefaultDeploymentUniqueLabelKey] != hash || !runsTemplate(p, current.Spec.Template.Spec) {
			return nil, set(StatusProgressing, ReasonPodsNotOfTemplate, "pod %s of ReplicaSet %s does not run its template", p.Name, current.Name), true
		}
		if !samePulls(p, pulled) {
			return nil, set(StatusProgressing, ReasonPodsNotOfTemplate, "pod %s of ReplicaSet %s runs another image under the tag of its template than its other pods", p.Name, current.Name), true
		}
		running++
		if p.DeletionTimestamp == nil && podReady(p) && containersReady(p) {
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

// runsTemplate: the pod runs what the template runs. Each container and init container of
// the template is in the pod under its name, equal to the template's (sameContainer), the
// pod has no other container, and every volume of the template is in the pod as the template
// declares it. A pod the ReplicaSet adopted with its labels but another program,
// configuration or probe does not run the template. A pod whose spec changed after it was
// created (the image of a pod can be updated) runs it only once the kubelet reported its
// readiness for that spec. And the spec says what should run, not what runs: each container
// must also report, in its status, the image the template names (runsImage).
func runsTemplate(pod corev1.Pod, tmpl corev1.PodSpec) bool {
	if !sameContainers(pod.Spec.Containers, tmpl.Containers) || !sameContainers(pod.Spec.InitContainers, tmpl.InitContainers) {
		return false
	}
	for _, v := range tmpl.Volumes {
		i := slices.IndexFunc(pod.Spec.Volumes, func(p corev1.Volume) bool { return p.Name == v.Name })
		if i < 0 || !apiequality.Semantic.DeepEqual(pod.Spec.Volumes[i], v) {
			return false
		}
	}
	if !runsImages(pod.Status.ContainerStatuses, tmpl.Containers) || !runsImages(pod.Status.InitContainerStatuses, tmpl.InitContainers) {
		return false
	}
	if pod.Generation <= 1 {
		return true
	}
	c := readyCondition(pod)
	return c != nil && c.ObservedGeneration == pod.Generation
}

// samePulls: an image the template names by tag alone is one image in every pod of the
// template, the digest the first of them reports in its imageID: a tag moved between two
// pulls runs two programs under one template. The repository the node names may differ
// (normalization, a mirror); the digest may not. pulled holds, by container, the digest
// seen so far.
func samePulls(pod corev1.Pod, pulled map[string]string) bool {
	for _, st := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if strings.Contains(st.Image, "@") {
			continue
		}
		_, digest, _ := strings.Cut(st.ImageID, "@")
		if seen, ok := pulled[st.Name]; ok && seen != digest {
			return false
		}
		pulled[st.Name] = digest
	}
	return true
}

func runsImages(statuses []corev1.ContainerStatus, containers []corev1.Container) bool {
	for _, c := range containers {
		i := slices.IndexFunc(statuses, func(s corev1.ContainerStatus) bool { return s.Name == c.Name })
		if i < 0 || !runsImage(statuses[i], c.Image) {
			return false
		}
	}
	return true
}

// runsImage: the container status reports the image. An image pinned by digest runs when the
// node reports that digest as the one it pulled (imageID is <repository>@<digest>; install.sh of
// the kind cell checks controllers the same way): the name the node reports may be normalized
// or a tag. An image named by tag alone runs when the status names it exactly.
func runsImage(st corev1.ContainerStatus, image string) bool {
	if _, digest, ok := strings.Cut(image, "@"); ok {
		i := strings.LastIndex(st.ImageID, "@")
		return i >= 0 && st.ImageID[i+1:] == digest
	}
	return st.Image == image
}

func sameContainers(pod, tmpl []corev1.Container) bool {
	if len(pod) != len(tmpl) {
		return false
	}
	for _, c := range tmpl {
		i := slices.IndexFunc(pod, func(p corev1.Container) bool { return p.Name == c.Name })
		if i < 0 {
			return false
		}
		if !sameContainer(pod[i], c) {
			return false
		}
	}
	return true
}

// sameContainer: the container of the pod is the template's, field for field (image, command,
// arguments, working directory, ports, probes, lifecycle, configuration references, restart
// policy and the rest), but for what admission adds to a pod and not to its template: other
// variables and mounts (the identity of a pod, for one), and resources the template leaves
// unset (a LimitRange default). Every variable, mount and resource the template declares must
// be in the pod as the template declares it.
func sameContainer(p, c corev1.Container) bool {
	for _, e := range c.Env {
		i := slices.IndexFunc(p.Env, func(v corev1.EnvVar) bool { return v.Name == e.Name })
		if i < 0 || !apiequality.Semantic.DeepEqual(p.Env[i], e) {
			return false
		}
	}
	for _, m := range c.VolumeMounts {
		i := slices.IndexFunc(p.VolumeMounts, func(v corev1.VolumeMount) bool { return v.MountPath == m.MountPath })
		if i < 0 || !apiequality.Semantic.DeepEqual(p.VolumeMounts[i], m) {
			return false
		}
	}
	if !resourcesOf(p.Resources.Limits, c.Resources.Limits) || !resourcesOf(p.Resources.Requests, c.Resources.Requests) {
		return false
	}
	rest := p.DeepCopy()
	rest.Env, rest.VolumeMounts, rest.Resources = c.Env, c.VolumeMounts, c.Resources
	return apiequality.Semantic.DeepEqual(*rest, c)
}

// resourcesOf: every resource the template sets has the same quantity in the pod.
func resourcesOf(pod, tmpl corev1.ResourceList) bool {
	for name, q := range tmpl {
		got, ok := pod[name]
		if !ok || got.Cmp(q) != 0 {
			return false
		}
	}
	return true
}

func readyCondition(p corev1.Pod) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == corev1.PodReady {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

// containersReady: every container reports itself ready, as the pod's Ready condition says it
// should. A pod that says it is ready while one of its containers does not is not counted.
func containersReady(p corev1.Pod) bool {
	for _, st := range p.Status.ContainerStatuses {
		if !st.Ready {
			return false
		}
	}
	return len(p.Status.ContainerStatuses) == len(p.Spec.Containers)
}

func podReady(p corev1.Pod) bool {
	c := readyCondition(p)
	return c != nil && c.Status == corev1.ConditionTrue
}

// serviceServes checks the server's Service as kube-proxy reads it (pkg/proxy/
// endpointslicecache.go): every EndpointSlice labelled with the Service's name counts, whoever
// owns it; a port of a slice is a port of the Service when its name and protocol are, and
// traffic for it goes to the number the slice holds, at the first address of each endpoint.
// An endpoint that may take traffic on a port of the Service must be a ready pod of the
// current template, at its address and at the target port the Service resolves to for it.
// And in each address family of the Service, each of those pods must be behind every port of
// the Service, in whichever slice holds that port.
func serviceServes(exp Expectation, obs Observation, pods map[types.UID]corev1.Pod, set func(Status, Reason, string, ...any) Result) (Result, bool) {
	svc := obs.Service
	switch {
	case svc == nil:
		return set(StatusUnknown, ReasonServiceNotFound, "the Service is not there"), false
	case svc.UID != exp.ServiceUID:
		return set(StatusUnknown, ReasonServiceReplaced, "Service %s has UID %s, not %s", svc.Name, svc.UID, exp.ServiceUID), false
	case svc.DeletionTimestamp != nil:
		return set(StatusUnknown, ReasonServiceDeleting, "Service %s is being deleted", svc.Name), false
	case svc.Spec.Type == corev1.ServiceTypeExternalName:
		return set(StatusUnknown, ReasonServiceNotProxied, "Service %s is an ExternalName, which DNS resolves and kube-proxy does not route to its slices", svc.Name), false
	case len(svc.Spec.Ports) == 0:
		return set(StatusUnknown, ReasonServiceWithoutPorts, "Service %s declares no port, which kube-proxy routes nothing to", svc.Name), false
	}
	families := []discoveryv1.AddressType{discoveryv1.AddressTypeIPv4}
	if len(svc.Spec.IPFamilies) > 0 {
		families = families[:0]
		for _, f := range svc.Spec.IPFamilies {
			families = append(families, discoveryv1.AddressType(f))
		}
	}
	// serving[family][service port] is the set of pods ready behind that port.
	type key struct {
		family discoveryv1.AddressType
		port   string
	}
	serving := map[key]map[types.UID]bool{}
	for _, slice := range obs.EndpointSlices {
		if slice.Labels[discoveryv1.LabelServiceName] != svc.Name {
			continue
		}
		for _, port := range slice.Ports {
			sp, ok := servicePort(svc, port)
			if !ok || port.Port == nil {
				// No port of the Service: kube-proxy sends nothing to it.
				continue
			}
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
				if target, ok := targetPort(sp, p); !ok || target != *port.Port {
					return set(StatusProgressing, ReasonEndpointsServeOtherPods, "Service %s routes port %s of pod %s to %d, not to its target port", svc.Name, sp.Name, p.Name, *port.Port), false
				}
				if readyEndpoint(ep) {
					k := key{slice.AddressType, sp.Name}
					if serving[k] == nil {
						serving[k] = map[types.UID]bool{}
					}
					serving[k][p.UID] = true
				}
			}
		}
	}
	for _, f := range families {
		for _, sp := range svc.Spec.Ports {
			if n := len(serving[key{f, sp.Name}]); n < len(pods) {
				return set(StatusProgressing, ReasonEndpointsNotReady, "Service %s routes port %s to %d of %d ready pods over %s", svc.Name, sp.Name, n, len(pods), f), false
			}
		}
	}
	return Result{}, true
}

// servicePort is the port of the Service a port of a slice is, by name and protocol, the key
// kube-proxy uses; an absent protocol is TCP on either side, as the API defaults it.
func servicePort(svc *corev1.Service, port discoveryv1.EndpointPort) (corev1.ServicePort, bool) {
	name, protocol := "", corev1.ProtocolTCP
	if port.Name != nil {
		name = *port.Name
	}
	if port.Protocol != nil {
		protocol = *port.Protocol
	}
	for _, sp := range svc.Spec.Ports {
		p := sp.Protocol
		if p == "" {
			p = corev1.ProtocolTCP
		}
		if sp.Name == name && p == protocol {
			return sp, true
		}
	}
	return corev1.ServicePort{}, false
}

// targetPort is the port of pod a port of the Service sends to, as the EndpointSlice
// controller resolves it: an absent target port is the Service's port, as the API defaults it,
// and anything else is the controller's own FindPort (a number is itself; a name is the port of
// that name and protocol a container declares, or else a restartable init container, such as
// the in-flight proxy of routes).
func targetPort(sp corev1.ServicePort, pod corev1.Pod) (int32, bool) {
	if sp.TargetPort == (intstr.IntOrString{}) {
		return sp.Port, true
	}
	if sp.Protocol == "" {
		sp.Protocol = corev1.ProtocolTCP
	}
	port, err := endpointslice.FindPort(&pod, &sp)
	if err != nil || port <= 0 || port > math.MaxInt32 {
		return 0, false
	}
	return int32(port), true
}

// readyEndpoint: an absent ready condition means ready (EndpointConditions).
func readyEndpoint(ep discoveryv1.Endpoint) bool {
	return ep.Conditions.Ready == nil || *ep.Conditions.Ready
}

// takesTraffic: ready, or serving while it terminates, which kube-proxy routes to when a
// node has no ready endpoint left (pkg/proxy/topology.go). An absent serving condition means
// serving; a serving endpoint that is not terminating and not ready takes nothing.
func takesTraffic(ep discoveryv1.Endpoint) bool {
	terminating := ep.Conditions.Terminating != nil && *ep.Conditions.Terminating
	serving := ep.Conditions.Serving == nil || *ep.Conditions.Serving
	return readyEndpoint(ep) || (terminating && serving)
}

// atPodAddress: the first address of the endpoint, the one kube-proxy sends to, is the pod's.
func atPodAddress(ep discoveryv1.Endpoint, p corev1.Pod) bool {
	if len(ep.Addresses) == 0 {
		return false
	}
	return slices.ContainsFunc(p.Status.PodIPs, func(ip corev1.PodIP) bool { return ip.IP == ep.Addresses[0] })
}

func endpointName(ep discoveryv1.Endpoint) string {
	if ep.TargetRef == nil {
		return fmt.Sprintf("%v, an endpoint without a pod", ep.Addresses)
	}
	return fmt.Sprintf("%s %s at %v", ep.TargetRef.Kind, ep.TargetRef.Name, ep.Addresses)
}
