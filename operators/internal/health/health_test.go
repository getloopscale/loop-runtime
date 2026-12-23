// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package health_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/health"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

const (
	depUID     = types.UID("dep-uid")
	svcUID     = types.UID("svc-uid")
	currentRS  = types.UID("rs-current")
	previousRS = types.UID("rs-previous")
	revision   = int64(7)
)

func controller(uid types.UID) []metav1.OwnerReference {
	return []metav1.OwnerReference{{UID: uid, Controller: ptr.To(true)}}
}

func pod(name string, rs types.UID, ready bool) corev1.Pod {
	cond := corev1.ConditionFalse
	if ready {
		cond = corev1.ConditionTrue
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), OwnerReferences: controller(rs)},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: cond}}},
	}
}

func endpoint(podName string, ready bool) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{
		Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(ready)},
		TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: podName, UID: types.UID(podName)},
	}
}

func slice(owner types.UID, endpoints ...discoveryv1.Endpoint) discoveryv1.EndpointSlice {
	return discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "web-x", Labels: map[string]string{discoveryv1.LabelServiceName: "web"}, OwnerReferences: controller(owner)},
		Endpoints:  endpoints,
	}
}

// healthy is a server at two replicas of its current template, both ready and behind its
// Service, with the route proven.
func healthy() (health.Expectation, health.Observation) {
	exp := health.Expectation{Role: health.RoleServerDirect, Revision: revision, DeploymentUID: depUID, ServiceUID: svcUID}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", UID: depUID, Generation: 4, Annotations: map[string]string{"deployment.kubernetes.io/revision": "3"}},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(int32(2))},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 4, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
				{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}},
	}
	obs := health.Observation{
		Deployment: dep,
		ReplicaSets: []appsv1.ReplicaSet{
			{ObjectMeta: metav1.ObjectMeta{Name: "web-3", UID: currentRS, OwnerReferences: controller(depUID), Annotations: map[string]string{"deployment.kubernetes.io/revision": "3"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "web-2", UID: previousRS, OwnerReferences: controller(depUID), Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"}}},
		},
		Pods:           []corev1.Pod{pod("web-3-a", currentRS, true), pod("web-3-b", currentRS, true)},
		Service:        &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: svcUID}},
		EndpointSlices: []discoveryv1.EndpointSlice{slice(svcUID, endpoint("web-3-a", true), endpoint("web-3-b", true))},
		Evidence:       health.Evidence{TemplateApplied: true, RouteProven: true},
		Stable:         true,
	}
	return exp, obs
}

func worker() (health.Expectation, health.Observation) {
	exp, obs := healthy()
	exp.Role, exp.ServiceUID = health.RoleWorkerReplicas, ""
	obs.Service, obs.EndpointSlices, obs.Evidence.RouteProven = nil, nil, false
	return exp, obs
}

// TestReadinessByComponentRole takes each rule of a role and its negation: only the component
// that meets every rule is ready, and each one it misses has its own status and reason.
func TestReadinessByComponentRole(t *testing.T) {
	for _, tc := range []struct {
		name   string
		base   func() (health.Expectation, health.Observation)
		change func(*health.Expectation, *health.Observation)
		status health.Status
		reason health.Reason
	}{
		{"a server meeting every rule", healthy, func(*health.Expectation, *health.Observation) {}, health.StatusReady, health.ReasonReady},
		{"a worker meeting every rule, with no Service or route", worker, func(*health.Expectation, *health.Observation) {}, health.StatusReady, health.ReasonReady},
		{"a role with no rule here", healthy, func(e *health.Expectation, _ *health.Observation) { e.Role = "server-canary" },
			health.StatusUnknown, health.ReasonUnsupportedRole},
		{"no Deployment", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment = nil },
			health.StatusUnknown, health.ReasonWorkloadNotFound},
		{"a Deployment of the same name the operator did not create", healthy, func(e *health.Expectation, _ *health.Observation) { e.DeploymentUID = "other" },
			health.StatusUnknown, health.ReasonWorkloadReplaced},
		{"the scale changed while the Deployment was read", healthy, func(_ *health.Expectation, o *health.Observation) { o.Stable = false },
			health.StatusUnknown, health.ReasonChangedDuringReading},
		{"a generation the controller has not observed", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Generation = 5 },
			health.StatusProgressing, health.ReasonGenerationNotObserved},
		{"a template the operator did not apply", healthy, func(_ *health.Expectation, o *health.Observation) { o.Evidence.TemplateApplied = false },
			health.StatusProgressing, health.ReasonTemplateNotApplied},
		{"a rollout past its progress deadline", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.Status.Conditions[0] = appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}
		}, health.StatusStalled, health.ReasonProgressDeadline},
		{"zero replicas", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Spec.Replicas = ptr.To(int32(0)) },
			health.StatusUnknown, health.ReasonScaleOutsideRole},
		{"a scale raised past the updated replicas", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Spec.Replicas = ptr.To(int32(3)) },
			health.StatusProgressing, health.ReasonReplicasNotUpdated},
		{"the previous version still ready", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.Status.Replicas = 3
			o.Pods = append(o.Pods, pod("web-2-a", previousRS, true))
		}, health.StatusProgressing, health.ReasonOldReplicasPending},
		{"replicas not ready", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Status.ReadyReplicas = 1 },
			health.StatusProgressing, health.ReasonReplicasNotReady},
		{"replicas not available", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Status.AvailableReplicas = 1 },
			health.StatusProgressing, health.ReasonReplicasNotAvailable},
		{"no ReplicaSet at the Deployment's revision", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.Annotations["deployment.kubernetes.io/revision"] = "4"
		}, health.StatusUnknown, health.ReasonCurrentPodsUnknown},
		{"a ReplicaSet at the revision controlled by another Deployment", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.ReplicaSets[0].OwnerReferences = controller("other")
		}, health.StatusUnknown, health.ReasonCurrentPodsUnknown},
		{"a status counting a pod that is not ready", healthy, func(_ *health.Expectation, o *health.Observation) { o.Pods[1] = pod("web-3-b", currentRS, false) },
			health.StatusProgressing, health.ReasonReplicasNotReady},
		{"a ready pod being deleted", healthy, func(_ *health.Expectation, o *health.Observation) { o.Pods[1].DeletionTimestamp = &metav1.Time{} },
			health.StatusProgressing, health.ReasonReplicasNotReady},
		{"no Service", healthy, func(_ *health.Expectation, o *health.Observation) { o.Service = nil },
			health.StatusUnknown, health.ReasonServiceNotFound},
		{"a Service of the same name the operator did not create", healthy, func(e *health.Expectation, _ *health.Observation) { e.ServiceUID = "other" },
			health.StatusUnknown, health.ReasonServiceReplaced},
		{"a Service routing to a pod of the previous version", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Pods = append(o.Pods, pod("web-2-a", previousRS, true))
			o.EndpointSlices[0].Endpoints = append(o.EndpointSlices[0].Endpoints, endpoint("web-2-a", true))
		}, health.StatusProgressing, health.ReasonEndpointsServeOldPods},
		{"a Service with an endpoint not ready", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints[1] = endpoint("web-3-b", false)
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"endpoints of a slice another Service owns", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].OwnerReferences = controller("other")
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"a route not proven for the revision", healthy, func(_ *health.Expectation, o *health.Observation) { o.Evidence.RouteProven = false },
			health.StatusProgressing, health.ReasonRouteNotProven},
		{"a worker with a pod not ready", worker, func(_ *health.Expectation, o *health.Observation) { o.Pods[0] = pod("web-3-a", currentRS, false) },
			health.StatusProgressing, health.ReasonReplicasNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp, obs := tc.base()
			tc.change(&exp, &obs)
			got := health.Evaluate(exp, obs)
			if got.Status != tc.status || got.Reason != tc.reason {
				t.Fatalf("got %s/%s (%s), want %s/%s", got.Status, got.Reason, got.Message, tc.status, tc.reason)
			}
			if got.Certifies(revision) != (tc.status == health.StatusReady) {
				t.Fatalf("Certifies(%d) = %v for %s", revision, got.Certifies(revision), got.Status)
			}
		})
	}
}

// A ready result certifies its own revision and no other: starting a new revision
// invalidates the readiness of the previous one.
func TestReadinessIsOfOneRevision(t *testing.T) {
	exp, obs := healthy()
	got := health.Evaluate(exp, obs)
	if !got.Certifies(revision) {
		t.Fatalf("the healthy server does not certify its revision: %+v", got)
	}
	if got.Certifies(revision + 1) {
		t.Fatal("a result of the previous revision certified the next one")
	}
}

// The revision is ready only when every component certifies it: a healthy server with its
// worker unavailable is not.
func TestRevisionNeedsEveryComponent(t *testing.T) {
	sexp, sobs := healthy()
	wexp, wobs := worker()
	wobs.Pods[0] = pod("web-3-a", currentRS, false)
	results := []health.Result{health.Evaluate(sexp, sobs), health.Evaluate(wexp, wobs)}
	if health.CertifiesAll(results, revision) {
		t.Fatal("a revision with its worker unavailable was certified")
	}
	if health.CertifiesAll(nil, revision) {
		t.Fatal("a revision with no component was certified")
	}
	wobs.Pods[0] = pod("web-3-a", currentRS, true)
	results[1] = health.Evaluate(wexp, wobs)
	if !health.CertifiesAll(results, revision) {
		t.Fatalf("a revision with every component ready was not certified: %+v", results)
	}
}
