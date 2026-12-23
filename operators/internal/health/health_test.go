// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package health_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/health"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

const (
	depUID      = types.UID("dep-uid")
	svcUID      = types.UID("svc-uid")
	currentRS   = types.UID("rs-current")
	previousRS  = types.UID("rs-previous")
	newImage    = "registry.example/web@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	oldImage    = "registry.example/web@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	newHash     = "h3"
	routeDigest = "route-7"
	oldHash     = "h2"
)

var (
	release = health.Release{Environment: "env-a", Epoch: 1, Revision: 7}
	created = metav1.Unix(1000, 0)
)

func controller(uid types.UID) []metav1.OwnerReference {
	return []metav1.OwnerReference{{UID: uid, Controller: ptr.To(true)}}
}

func template(image, hash string) corev1.PodTemplateSpec {
	labels := map[string]string{"app": "web"}
	if hash != "" {
		labels[appsv1.DefaultDeploymentUniqueLabelKey] = hash
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: image,
			Ports: []corev1.ContainerPort{{Name: "platform-http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}}}}},
	}
}

func replicaSet(name string, uid types.UID, image, hash, revision string, at metav1.Time) appsv1.ReplicaSet {
	return appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid, CreationTimestamp: at, OwnerReferences: controller(depUID),
			Labels:      map[string]string{"app": "web", appsv1.DefaultDeploymentUniqueLabelKey: hash},
			Annotations: map[string]string{"deployment.kubernetes.io/revision": revision}},
		Spec: appsv1.ReplicaSetSpec{Template: template(image, hash)},
	}
}

func pod(name string, rs types.UID, image, hash, ip string, ready bool) corev1.Pod {
	cond := corev1.ConditionFalse
	if ready {
		cond = corev1.ConditionTrue
	}
	t := template(image, hash)
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), OwnerReferences: controller(rs), Labels: t.Labels},
		Spec:       t.Spec,
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip, PodIPs: []corev1.PodIP{{IP: ip}},
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: cond}},
			ContainerStatuses: []corev1.ContainerStatus{running("web", image, ready)}},
	}
}

// running is the status of a container the kubelet started from image. The node reports the
// image it pulled by its digest in imageID (install.sh of the kind cell checks the same field).
func running(name, image string, ready bool) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, Image: image, ImageID: image, Ready: ready,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
}

// withSidecar gives the template and every pod a restartable init container, as routes.NewSidecar
// builds the in-flight proxy, declaring port inflight.
func withSidecar(o *health.Observation, image string) {
	sidecar := corev1.Container{Name: "inflight-proxy", Image: image, RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
		Ports: []corev1.ContainerPort{{Name: "inflight", ContainerPort: 8080, Protocol: corev1.ProtocolTCP}}}
	o.Deployment.Spec.Template.Spec.InitContainers = []corev1.Container{sidecar}
	for i := range o.ReplicaSets {
		o.ReplicaSets[i].Spec.Template.Spec.InitContainers = []corev1.Container{sidecar}
	}
	for i := range o.Pods {
		o.Pods[i].Spec.InitContainers = []corev1.Container{sidecar}
		o.Pods[i].Status.InitContainerStatuses = []corev1.ContainerStatus{running(sidecar.Name, image, true)}
	}
}

// byTag names the image of the template and of every pod by tag alone.
func byTag(o *health.Observation, image string) {
	o.Deployment.Spec.Template.Spec.Containers[0].Image = image
	o.ReplicaSets[1].Spec.Template.Spec.Containers[0].Image = image
	for i := range o.Pods {
		o.Pods[i].Spec.Containers[0].Image = image
		o.Pods[i].Status.ContainerStatuses[0].Image = image
	}
}

func endpoint(podName, ip string, ready *bool) discoveryv1.Endpoint {
	return discoveryv1.Endpoint{
		Addresses:  []string{ip},
		Conditions: discoveryv1.EndpointConditions{Ready: ready},
		TargetRef:  &corev1.ObjectReference{Kind: "Pod", Name: podName, UID: types.UID(podName)},
	}
}

func slice(name string, owner types.UID, family discoveryv1.AddressType, endpoints ...discoveryv1.Endpoint) discoveryv1.EndpointSlice {
	return discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: name, Labels: map[string]string{discoveryv1.LabelServiceName: "web"}, OwnerReferences: controller(owner)},
		AddressType: family,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("http"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(8080))}},
		Endpoints:   endpoints,
	}
}

// healthy is a server at two replicas of its current template, both ready and behind its
// Service, with the route proven, and the ReplicaSet of the previous template scaled to zero.
func healthy() (health.Expectation, health.Observation) {
	exp := health.Expectation{Component: "web", Role: health.RoleServerDirect, Release: release, MinReplicas: 2, DeploymentUID: depUID, ServiceUID: svcUID, RouteDigest: routeDigest}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", UID: depUID, Generation: 4, Annotations: map[string]string{"deployment.kubernetes.io/revision": "3"}},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: template(newImage, "")},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 4, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
				{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}},
	}
	obs := health.Observation{
		Deployment: dep,
		ReplicaSets: []appsv1.ReplicaSet{
			replicaSet("web-h2", previousRS, oldImage, oldHash, "2", metav1.Unix(500, 0)),
			replicaSet("web-h3", currentRS, newImage, newHash, "3", created),
		},
		Pods: []corev1.Pod{pod("web-a", currentRS, newImage, newHash, "10.0.0.1", true), pod("web-b", currentRS, newImage, newHash, "10.0.0.2", true)},
		Service: &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: svcUID},
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080)}}, IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}}},
		EndpointSlices: []discoveryv1.EndpointSlice{slice("web-x", svcUID, discoveryv1.AddressTypeIPv4,
			endpoint("web-a", "10.0.0.1", ptr.To(true)), endpoint("web-b", "10.0.0.2", ptr.To(true)))},
		Evidence: health.Evidence{TemplateApplied: release, RouteProven: proof(exp)},
		Stable:   true,
	}
	return exp, obs
}

func worker() (health.Expectation, health.Observation) {
	exp, obs := healthy()
	exp.Component, exp.Role, exp.ServiceUID, exp.RouteDigest = "worker", health.RoleWorkerReplicas, "", ""
	obs.Service, obs.EndpointSlices, obs.Evidence.RouteProven = nil, nil, health.RouteProof{}
	return exp, obs
}

// proof is the route proof B27 gives the server of exp.
func proof(exp health.Expectation) health.RouteProof {
	return health.RouteProof{Release: exp.Release, Component: exp.Component, DeploymentUID: exp.DeploymentUID, ServiceUID: exp.ServiceUID, RouteDigest: exp.RouteDigest}
}

// eachPod changes the first container of the template, of both ReplicaSets and of every pod.
func everywhere(o *health.Observation, change func(*corev1.Container)) {
	change(&o.Deployment.Spec.Template.Spec.Containers[0])
	for i := range o.ReplicaSets {
		change(&o.ReplicaSets[i].Spec.Template.Spec.Containers[0])
	}
	for i := range o.Pods {
		change(&o.Pods[i].Spec.Containers[0])
	}
}

func execProbe(command ...string) *corev1.Probe {
	return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: command}}, PeriodSeconds: 10}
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
		{"endpoints with no ready condition, which means ready", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints = []discoveryv1.Endpoint{endpoint("web-a", "10.0.0.1", nil), endpoint("web-b", "10.0.0.2", nil)}
		}, health.StatusReady, health.ReasonReady},
		{"the replica sets listed in the other order", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.ReplicaSets[0], o.ReplicaSets[1] = o.ReplicaSets[1], o.ReplicaSets[0]
		}, health.StatusReady, health.ReasonReady},
		{"a Deployment with no revision annotation", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.Annotations = nil
		}, health.StatusReady, health.ReasonReady},
		{"a role with no rule here", healthy, func(e *health.Expectation, _ *health.Observation) { e.Role = "server-canary" },
			health.StatusUnknown, health.ReasonUnsupportedRole},
		{"an expectation with no release", healthy, func(e *health.Expectation, o *health.Observation) {
			e.Release, o.Evidence = health.Release{}, health.Evidence{}
		}, health.StatusUnknown, health.ReasonInvalidExpectation},
		{"an expectation with a negative replica floor", healthy, func(e *health.Expectation, _ *health.Observation) { e.MinReplicas = -1 },
			health.StatusUnknown, health.ReasonInvalidExpectation},
		{"an expectation with no environment", healthy, func(e *health.Expectation, o *health.Observation) {
			e.Release.Environment = ""
			o.Evidence = health.Evidence{TemplateApplied: e.Release, RouteProven: proof(*e)}
		}, health.StatusUnknown, health.ReasonInvalidExpectation},
		// The autoscaler's floor may be zero (scalebounds.CertifyFloor): a server it keeps at two
		// replicas is ready all the same.
		{"a server whose autoscaler may scale it to zero", healthy, func(e *health.Expectation, _ *health.Observation) { e.MinReplicas = 0 },
			health.StatusReady, health.ReasonReady},
		{"a worker whose autoscaler may scale it to zero", worker, func(e *health.Expectation, _ *health.Observation) { e.MinReplicas = 0 },
			health.StatusReady, health.ReasonReady},
		// kube-proxy (pkg/proxy/endpointslicecache.go) keys a slice's port by name and protocol,
		// sends to the number the slice holds, and to the first address of an endpoint.
		{"a slice that sends the Service's port to another target port", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Ports[0].Port = ptr.To(int32(9090))
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"a slice port of another protocol", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Ports[0].Protocol = ptr.To(corev1.ProtocolUDP)
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"a slice port with no protocol, which is TCP", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Ports[0].Protocol = nil
		}, health.StatusReady, health.ReasonReady},
		{"a Service port with no target port, which is its port", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports[0].TargetPort = intstr.IntOrString{}
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"a Service port with no target port, to its port", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports[0].TargetPort = intstr.IntOrString{}
			o.EndpointSlices[0].Ports[0].Port = ptr.To(int32(80))
		}, health.StatusReady, health.ReasonReady},
		{"a named target port the pods do not declare", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports[0].TargetPort = intstr.FromString("other-http")
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"a port of the Service no slice holds", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports = append(o.Service.Spec.Ports, corev1.ServicePort{Name: "metrics", Protocol: corev1.ProtocolTCP, Port: 9100, TargetPort: intstr.FromInt32(9100)})
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		// The EndpointSlice controller resolves a named port in the containers, then in the
		// restartable init containers (FindPort): the in-flight proxy of routes is one.
		{"a named target port the restartable sidecar declares", healthy, func(_ *health.Expectation, o *health.Observation) {
			withSidecar(o, newImage)
			o.Service.Spec.Ports[0].TargetPort = intstr.FromString("inflight")
		}, health.StatusReady, health.ReasonReady},
		{"a named target port only a plain init container declares", healthy, func(_ *health.Expectation, o *health.Observation) {
			withSidecar(o, newImage)
			o.Deployment.Spec.Template.Spec.InitContainers[0].RestartPolicy = nil
			for i := range o.ReplicaSets {
				o.ReplicaSets[i].Spec.Template.Spec.InitContainers[0].RestartPolicy = nil
			}
			for i := range o.Pods {
				o.Pods[i].Spec.InitContainers[0].RestartPolicy = nil
			}
			o.Service.Spec.Ports[0].TargetPort = intstr.FromString("inflight")
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		// A Service with no port routes nothing through kube-proxy; server-direct has no rule for it.
		{"a Service with no port", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports, o.Service.Spec.ClusterIP = nil, corev1.ClusterIPNone
			o.EndpointSlices = nil
		}, health.StatusUnknown, health.ReasonServiceWithoutPorts},
		{"a named target port the pods declare", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports[0].TargetPort = intstr.FromString("platform-http")
		}, health.StatusReady, health.ReasonReady},
		{"a named target port of a Service port with no protocol", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports[0].TargetPort = intstr.FromString("platform-http")
			o.Service.Spec.Ports[0].Protocol = ""
		}, health.StatusReady, health.ReasonReady},
		{"a named target port the pods declare at another number", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports[0].TargetPort = intstr.FromString("platform-http")
			o.EndpointSlices[0].Ports[0].Port = ptr.To(int32(9090))
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"an endpoint whose first address is not its pod's", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints[0].Addresses = []string{"10.0.0.9", "10.0.0.1"}
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"each port of the Service in a slice of its own", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Ports = append(o.Service.Spec.Ports, corev1.ServicePort{Name: "metrics", Protocol: corev1.ProtocolTCP, Port: 9100, TargetPort: intstr.FromInt32(9100)})
			metrics := slice("web-m", svcUID, discoveryv1.AddressTypeIPv4, endpoint("web-a", "10.0.0.1", ptr.To(true)), endpoint("web-b", "10.0.0.2", ptr.To(true)))
			metrics.Ports = []discoveryv1.EndpointPort{{Name: ptr.To("metrics"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(9100))}}
			o.EndpointSlices = append(o.EndpointSlices, metrics)
		}, health.StatusReady, health.ReasonReady},
		{"a slice of a port the Service no longer has, to an old pod", healthy, func(_ *health.Expectation, o *health.Observation) {
			gone := slice("web-old", svcUID, discoveryv1.AddressTypeIPv4, endpoint("web-old", "10.0.0.7", ptr.To(true)))
			gone.Ports = []discoveryv1.EndpointPort{{Name: ptr.To("admin"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(9000))}}
			o.EndpointSlices = append(o.EndpointSlices, gone)
		}, health.StatusReady, health.ReasonReady},
		// kube-proxy reads an absent serving as serving, and falls back to the endpoints that
		// serve while they terminate when a node has no ready one (pkg/proxy/topology.go).
		{"an old endpoint terminating with no serving condition", healthy, func(_ *health.Expectation, o *health.Observation) {
			ep := endpoint("web-old", "10.0.0.7", ptr.To(false))
			ep.Conditions.Terminating = ptr.To(true)
			o.EndpointSlices[0].Endpoints = append(o.EndpointSlices[0].Endpoints, ep)
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"an old endpoint serving but neither ready nor terminating", healthy, func(_ *health.Expectation, o *health.Observation) {
			ep := endpoint("web-old", "10.0.0.7", ptr.To(false))
			ep.Conditions.Serving, ep.Conditions.Terminating = ptr.To(true), ptr.To(false)
			o.EndpointSlices[0].Endpoints = append(o.EndpointSlices[0].Endpoints, ep)
		}, health.StatusReady, health.ReasonReady},
		// A worker the ReplicaSet already replaced still takes work in its grace period.
		{"a third worker of the current template being deleted", worker, func(_ *health.Expectation, o *health.Observation) {
			extra := pod("web-c", currentRS, newImage, newHash, "10.0.0.3", true)
			extra.DeletionTimestamp = &created
			o.Pods = append(o.Pods, extra)
		}, health.StatusProgressing, health.ReasonReplicasNotConverged},
		{"a third worker of the current ReplicaSet with the old image being deleted", worker, func(_ *health.Expectation, o *health.Observation) {
			extra := pod("web-c", currentRS, oldImage, newHash, "10.0.0.3", true)
			extra.DeletionTimestamp = &created
			o.Pods = append(o.Pods, extra)
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		// A pod runs the template only if it runs each of its containers as the template says.
		{"a pod of the current ReplicaSet running another command", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Spec.Containers[0].Command = []string{"sleep", "infinity"}
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod of the current ReplicaSet with other arguments", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Spec.Containers[0].Args = []string{"--other"}
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod of the current ReplicaSet with a sidecar of the old image", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Spec.InitContainers = []corev1.Container{{Name: "agent", Image: oldImage, RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways)}}
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod running the template's sidecar as a plain init container", worker, func(_ *health.Expectation, o *health.Observation) {
			sidecar := corev1.Container{Name: "agent", Image: newImage, RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways)}
			o.Deployment.Spec.Template.Spec.InitContainers = []corev1.Container{sidecar}
			o.ReplicaSets[1].Spec.Template.Spec.InitContainers = []corev1.Container{sidecar}
			o.Pods[0].Spec.InitContainers = []corev1.Container{sidecar}
			sidecar.RestartPolicy = nil
			o.Pods[1].Spec.InitContainers = []corev1.Container{sidecar}
			for i := range o.Pods {
				o.Pods[i].Status.InitContainerStatuses = []corev1.ContainerStatus{running("agent", newImage, true)}
			}
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		// The spec says what should run; the container status says what runs.
		{"a pod whose container runs the old image", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Status.ContainerStatuses[0] = running("web", oldImage, true)
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod changed after creation, reported for its new spec, still running the old image", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Generation = 2
			o.Pods[1].Status.ObservedGeneration = 2
			o.Pods[1].Status.Conditions[0].ObservedGeneration = 2
			o.Pods[1].Status.ContainerStatuses[0] = running("web", oldImage, true)
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod with no status for a container of the template", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Status.ContainerStatuses = nil
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod whose node names the image by tag and its pulled digest", worker, func(_ *health.Expectation, o *health.Observation) {
			for i := range o.Pods {
				o.Pods[i].Status.ContainerStatuses[0].Image = "registry.example/web:v3"
				o.Pods[i].Status.ContainerStatuses[0].ImageID = "docker.io/registry.example/web@sha256:3333333333333333333333333333333333333333333333333333333333333333"
			}
		}, health.StatusReady, health.ReasonReady},
		{"a pod whose node pulled another digest under the same name", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Status.ContainerStatuses[0].ImageID = "registry.example/web@sha256:2222222222222222222222222222222222222222222222222222222222222222"
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"an image named by tag that the node reports by the same name", worker, func(_ *health.Expectation, o *health.Observation) {
			byTag(o, "registry.example/web:v3")
		}, health.StatusReady, health.ReasonReady},
		{"an image named by tag whose pods pulled different digests", worker, func(_ *health.Expectation, o *health.Observation) {
			byTag(o, "registry.example/web:v3")
			o.Pods[1].Status.ContainerStatuses[0].ImageID = "registry.example/web@" + oldImage[len("registry.example/web@"):]
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"an image named by tag whose nodes name the one digest they pulled differently", worker, func(_ *health.Expectation, o *health.Observation) {
			byTag(o, "registry.example/web:v3")
			o.Pods[1].Status.ContainerStatuses[0].ImageID = "docker.io/mirror/web@" + newImage[len("registry.example/web@"):]
		}, health.StatusReady, health.ReasonReady},
		{"an image named by tag that the node reports by another", worker, func(_ *health.Expectation, o *health.Observation) {
			byTag(o, "registry.example/web:v3")
			o.Pods[1].Status.ContainerStatuses[0].Image = "registry.example/web:v2"
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod whose sidecar runs the old image", worker, func(_ *health.Expectation, o *health.Observation) {
			withSidecar(o, newImage)
			o.Pods[1].Status.InitContainerStatuses[0] = running("inflight-proxy", oldImage, true)
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod whose new spec the kubelet has not acted on", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Generation = 2
			o.Pods[1].Status.ObservedGeneration = 1
			o.Pods[1].Status.Conditions[0].ObservedGeneration = 1
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod changed after creation whose readiness the kubelet reported for its new spec", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Generation = 2
			o.Pods[1].Status.ObservedGeneration = 2
			o.Pods[1].Status.Conditions[0].ObservedGeneration = 2
		}, health.StatusReady, health.ReasonReady},
		{"no Deployment", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment = nil },
			health.StatusUnknown, health.ReasonWorkloadNotFound},
		{"a Deployment of the same name the operator did not create", healthy, func(e *health.Expectation, _ *health.Observation) { e.DeploymentUID = "other" },
			health.StatusUnknown, health.ReasonWorkloadReplaced},
		{"a Deployment being deleted", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.DeletionTimestamp, o.Deployment.Finalizers = &created, []string{"example.com/hold"}
		}, health.StatusUnknown, health.ReasonWorkloadDeleting},
		{"objects that changed while they were read", healthy, func(_ *health.Expectation, o *health.Observation) { o.Stable = false },
			health.StatusUnknown, health.ReasonChangedDuringReading},
		{"a generation the controller has not observed", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Generation = 5 },
			health.StatusProgressing, health.ReasonGenerationNotObserved},
		{"an observed generation ahead of the Deployment", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Status.ObservedGeneration = 5 },
			health.StatusUnknown, health.ReasonGenerationAhead},
		{"a template the operator did not apply", healthy, func(_ *health.Expectation, o *health.Observation) { o.Evidence.TemplateApplied = health.Release{} },
			health.StatusProgressing, health.ReasonTemplateNotApplied},
		{"a template applied for the previous release", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Evidence.TemplateApplied = health.Release{Environment: release.Environment, Epoch: 1, Revision: 6}
		}, health.StatusProgressing, health.ReasonTemplateNotApplied},
		{"a template applied for the same revision of another epoch", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Evidence.TemplateApplied = health.Release{Environment: release.Environment, Epoch: 2, Revision: 7}
		}, health.StatusProgressing, health.ReasonTemplateNotApplied},
		// A paused Deployment takes no new template (Argo CD calls it Suspended).
		{"a paused Deployment otherwise ready", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Spec.Paused = true },
			health.StatusStalled, health.ReasonWorkloadPaused},
		{"a rollout past its progress deadline", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.Status.Conditions[0] = appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}
		}, health.StatusStalled, health.ReasonProgressDeadline},
		{"zero replicas", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Spec.Replicas = ptr.To(int32(0)) },
			health.StatusUnknown, health.ReasonScaleOutsideRole},
		{"a scale below what the release requires", healthy, func(e *health.Expectation, _ *health.Observation) { e.MinReplicas = 4 },
			health.StatusProgressing, health.ReasonScaleBelowRelease},
		{"a scale raised past the updated replicas", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Spec.Replicas = ptr.To(int32(3)) },
			health.StatusProgressing, health.ReasonReplicasNotUpdated},
		{"the previous version still counted", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.Status.Replicas = 3
			o.Pods = append(o.Pods, pod("web-old", previousRS, oldImage, oldHash, "10.0.0.9", true))
		}, health.StatusProgressing, health.ReasonOldReplicasPending},
		{"a scale down not converged yet", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 4, Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, AvailableReplicas: 3, Conditions: o.Deployment.Status.Conditions}
		}, health.StatusProgressing, health.ReasonReplicasNotConverged},
		{"more pods of the current template than the scale", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Pods = append(o.Pods, pod("web-c", currentRS, newImage, newHash, "10.0.0.3", true))
		}, health.StatusProgressing, health.ReasonReplicasNotConverged},
		{"replicas not ready", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Status.ReadyReplicas = 1 },
			health.StatusProgressing, health.ReasonReplicasNotReady},
		{"replicas not available", healthy, func(_ *health.Expectation, o *health.Observation) { o.Deployment.Status.AvailableReplicas = 1 },
			health.StatusProgressing, health.ReasonReplicasNotAvailable},
		{"no ReplicaSet with the Deployment's template", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.ReplicaSets = o.ReplicaSets[:1]
		}, health.StatusProgressing, health.ReasonCurrentReplicaSetNotFound},
		{"a ReplicaSet with the Deployment's template controlled by another Deployment", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.ReplicaSets[1].OwnerReferences = controller("other")
		}, health.StatusProgressing, health.ReasonCurrentReplicaSetNotFound},
		{"a ReplicaSet at the Deployment's revision with the previous template", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.ReplicaSets[0].Annotations["deployment.kubernetes.io/revision"] = "3"
			o.ReplicaSets = o.ReplicaSets[:1]
			o.Pods = []corev1.Pod{pod("web-a", previousRS, oldImage, oldHash, "10.0.0.1", true), pod("web-b", previousRS, oldImage, oldHash, "10.0.0.2", true)}
		}, health.StatusProgressing, health.ReasonCurrentReplicaSetNotFound},
		{"two ReplicaSets with the Deployment's template, the oldest is the controller's", healthy, func(_ *health.Expectation, o *health.Observation) {
			twin := replicaSet("web-h3b", "rs-twin", newImage, "h3b", "3", metav1.Unix(2000, 0))
			o.ReplicaSets = append([]appsv1.ReplicaSet{twin}, o.ReplicaSets...)
			o.Pods = []corev1.Pod{pod("web-a", "rs-twin", newImage, "h3b", "10.0.0.1", true), pod("web-b", "rs-twin", newImage, "h3b", "10.0.0.2", true)}
		}, health.StatusProgressing, health.ReasonOldReplicasPending},
		{"a ReplicaSet being deleted", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.ReplicaSets[1].DeletionTimestamp, o.ReplicaSets[1].Finalizers = &created, []string{"example.com/hold"}
		}, health.StatusUnknown, health.ReasonWorkloadDeleting},
		{"a status counting a pod that is not ready", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1] = pod("web-b", currentRS, newImage, newHash, "10.0.0.2", false)
		}, health.StatusProgressing, health.ReasonReplicasNotReady},
		{"a ready pod of the current template being deleted", healthy, func(_ *health.Expectation, o *health.Observation) { o.Pods[1].DeletionTimestamp = &created },
			health.StatusProgressing, health.ReasonReplicasNotReady},
		{"a pod adopted by the current ReplicaSet with another image", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Spec.Containers[0].Image = oldImage
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod of the current ReplicaSet with another template hash", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Labels = map[string]string{"app": "web", appsv1.DefaultDeploymentUniqueLabelKey: oldHash}
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod of the previous version still running while being deleted", worker, func(_ *health.Expectation, o *health.Observation) {
			old := pod("web-old", previousRS, oldImage, oldHash, "10.0.0.9", true)
			old.DeletionTimestamp = &created
			o.Pods = append(o.Pods, old)
		}, health.StatusProgressing, health.ReasonOldReplicasPending},
		{"a pod of the previous version the status does not count yet", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods = append(o.Pods, pod("web-old", previousRS, oldImage, oldHash, "10.0.0.9", true))
		}, health.StatusProgressing, health.ReasonOldReplicasPending},
		{"a pod of the previous version the Deployment no longer selects", worker, func(_ *health.Expectation, o *health.Observation) {
			old := pod("web-old", previousRS, oldImage, oldHash, "10.0.0.9", true)
			old.Labels = map[string]string{"app": "web-before"}
			o.Pods = append(o.Pods, old)
		}, health.StatusProgressing, health.ReasonOldReplicasPending},
		{"a pod the Deployment selects that no ReplicaSet controls", worker, func(_ *health.Expectation, o *health.Observation) {
			orphan := pod("web-orphan", "", oldImage, "", "10.0.0.8", true)
			orphan.OwnerReferences = nil
			o.Pods = append(o.Pods, orphan)
		}, health.StatusProgressing, health.ReasonOldReplicasPending},
		{"a pod of the previous version that has ended", worker, func(_ *health.Expectation, o *health.Observation) {
			old := pod("web-old", previousRS, oldImage, oldHash, "10.0.0.9", false)
			old.Status.Phase = corev1.PodSucceeded
			o.Pods = append(o.Pods, old)
		}, health.StatusReady, health.ReasonReady},
		{"no Service", healthy, func(_ *health.Expectation, o *health.Observation) { o.Service = nil },
			health.StatusUnknown, health.ReasonServiceNotFound},
		{"a Service of the same name the operator did not create", healthy, func(e *health.Expectation, _ *health.Observation) { e.ServiceUID = "other" },
			health.StatusUnknown, health.ReasonServiceReplaced},
		{"a Service being deleted", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.DeletionTimestamp, o.Service.Finalizers = &created, []string{"example.com/hold"}
		}, health.StatusUnknown, health.ReasonServiceDeleting},
		{"a Service routing to a pod of the previous version", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints = append(o.EndpointSlices[0].Endpoints, endpoint("web-old", "10.0.0.9", ptr.To(true)))
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"a pod of the previous version behind the Service with no ready condition", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints = append(o.EndpointSlices[0].Endpoints, endpoint("web-old", "10.0.0.9", nil))
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"a terminating pod of the previous version still serving", healthy, func(_ *health.Expectation, o *health.Observation) {
			ep := endpoint("web-old", "10.0.0.9", ptr.To(false))
			ep.Conditions.Serving, ep.Conditions.Terminating = ptr.To(true), ptr.To(true)
			o.EndpointSlices[0].Endpoints = append(o.EndpointSlices[0].Endpoints, ep)
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"an endpoint with no pod behind the Service", healthy, func(_ *health.Expectation, o *health.Observation) {
			ep := endpoint("x", "10.0.0.7", nil)
			ep.TargetRef = nil
			o.EndpointSlices[0].Endpoints = append(o.EndpointSlices[0].Endpoints, ep)
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"an endpoint naming something other than a pod, with a pod's UID", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints[1].TargetRef.Kind = "Node"
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"an endpoint naming a current pod at another address", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints[1].Addresses = []string{"10.0.0.9"}
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"a slice of the previous Service still labelled for this one", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices = append(o.EndpointSlices, slice("web-old", "svc-before", discoveryv1.AddressTypeIPv4, endpoint("web-old", "10.0.0.9", ptr.To(true))))
		}, health.StatusProgressing, health.ReasonEndpointsServeOtherPods},
		{"a Service with an endpoint not ready", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints[1] = endpoint("web-b", "10.0.0.2", ptr.To(false))
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"a current pod behind the Service serving but not ready", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Endpoints[1].Conditions = discoveryv1.EndpointConditions{Ready: ptr.To(false), Serving: ptr.To(true), Terminating: ptr.To(true)}
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"a slice of another Service", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Labels[discoveryv1.LabelServiceName] = "other"
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"a slice without the Service's port", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.EndpointSlices[0].Ports = nil
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"a pod behind a dual-stack Service in one address family only", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}
			o.Pods[1].Status.PodIPs = append(o.Pods[1].Status.PodIPs, corev1.PodIP{IP: "fd00::2"})
			o.EndpointSlices = append(o.EndpointSlices, slice("web-6", svcUID, discoveryv1.AddressTypeIPv6, endpoint("web-b", "fd00::2", ptr.To(true))))
		}, health.StatusProgressing, health.ReasonEndpointsNotReady},
		{"a route not proven for the release", healthy, func(_ *health.Expectation, o *health.Observation) { o.Evidence.RouteProven = health.RouteProof{} },
			health.StatusProgressing, health.ReasonRouteNotProven},
		{"a route proven for the previous release", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Evidence.RouteProven.Release = health.Release{Environment: release.Environment, Epoch: 1, Revision: 6}
		}, health.StatusProgressing, health.ReasonRouteNotProven},
		{"a route proven for another server of the release", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Evidence.RouteProven.Component = "api"
		}, health.StatusProgressing, health.ReasonRouteNotProven},
		{"a route proven to another Deployment", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Evidence.RouteProven.DeploymentUID = "other-dep"
		}, health.StatusProgressing, health.ReasonRouteNotProven},
		{"a route proven through another Service", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Evidence.RouteProven.ServiceUID = "other-svc"
		}, health.StatusProgressing, health.ReasonRouteNotProven},
		{"a route proven with another route digest", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Evidence.RouteProven.RouteDigest = "route-6"
		}, health.StatusProgressing, health.ReasonRouteNotProven},
		{"a server expectation with no route digest", healthy, func(e *health.Expectation, o *health.Observation) {
			e.RouteDigest = ""
			o.Evidence.RouteProven.RouteDigest = ""
		}, health.StatusUnknown, health.ReasonInvalidExpectation},
		{"an ExternalName Service with slices of the pods", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Service.Spec.Type, o.Service.Spec.ExternalName = corev1.ServiceTypeExternalName, "old.example.com"
		}, health.StatusUnknown, health.ReasonServiceNotProxied},
		{"a pod with another readiness probe", worker, func(_ *health.Expectation, o *health.Observation) {
			everywhere(o, func(c *corev1.Container) { c.ReadinessProbe = execProbe("/bin/false") })
			o.Pods[1].Spec.Containers[0].ReadinessProbe = execProbe("/bin/true")
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod without the probes of the template", worker, func(_ *health.Expectation, o *health.Observation) {
			everywhere(o, func(c *corev1.Container) {
				c.ReadinessProbe, c.LivenessProbe = execProbe("/bin/ready"), execProbe("/bin/live")
			})
			o.Pods[1].Spec.Containers[0].ReadinessProbe, o.Pods[1].Spec.Containers[0].LivenessProbe = nil, nil
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod consuming the ConfigMap of the previous release", worker, func(_ *health.Expectation, o *health.Observation) {
			everywhere(o, func(c *corev1.Container) {
				c.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "jobs-v7"}}}}
			})
			o.Pods[1].Spec.Containers[0].EnvFrom[0].ConfigMapRef.Name = "jobs-v6"
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod reading a variable from the previous ConfigMap", worker, func(_ *health.Expectation, o *health.Observation) {
			everywhere(o, func(c *corev1.Container) {
				c.Env = []corev1.EnvVar{{Name: "MODE", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "jobs-v7"}, Key: "mode"}}}}
			})
			o.Pods[1].Spec.Containers[0].Env[0].ValueFrom.ConfigMapKeyRef.Name = "jobs-v6"
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod mounting the volume of the previous ConfigMap", worker, func(_ *health.Expectation, o *health.Observation) {
			vol := func(name string) []corev1.Volume {
				return []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}}}}
			}
			o.Deployment.Spec.Template.Spec.Volumes = vol("jobs-v7")
			for i := range o.ReplicaSets {
				o.ReplicaSets[i].Spec.Template.Spec.Volumes = vol("jobs-v7")
			}
			o.Pods[0].Spec.Volumes, o.Pods[1].Spec.Volumes = vol("jobs-v7"), vol("jobs-v6")
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod mounting its configuration at another path", worker, func(_ *health.Expectation, o *health.Observation) {
			everywhere(o, func(c *corev1.Container) {
				c.VolumeMounts = []corev1.VolumeMount{{Name: "config", MountPath: "/etc/app"}}
			})
			o.Pods[1].Spec.Containers[0].VolumeMounts[0].MountPath = "/etc/old"
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod mounting another volume at the template's path", worker, func(_ *health.Expectation, o *health.Observation) {
			everywhere(o, func(c *corev1.Container) {
				c.VolumeMounts = []corev1.VolumeMount{{Name: "config", MountPath: "/etc/app"}}
			})
			o.Pods[1].Spec.Containers[0].VolumeMounts[0].Name = "config-v6"
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod in another working directory", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Spec.Containers[0].WorkingDir = "/old"
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod whose port of the template has another number", healthy, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Spec.Containers[0].Ports[0].ContainerPort = 9090
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod with resources the template does not set", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}
		}, health.StatusReady, health.ReasonReady},
		{"a pod with other resources than the template's", worker, func(_ *health.Expectation, o *health.Observation) {
			everywhere(o, func(c *corev1.Container) {
				c.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}
			})
			o.Pods[1].Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("256Mi")
		}, health.StatusProgressing, health.ReasonPodsNotOfTemplate},
		{"a pod with the variables, mounts and volumes an admission added", worker, func(_ *health.Expectation, o *health.Observation) {
			for i := range o.Pods {
				c := &o.Pods[i].Spec.Containers[0]
				c.Env = append(c.Env, corev1.EnvVar{Name: "AWS_ROLE_ARN", Value: "arn:aws:iam::1:role/r"})
				c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "aws-token", MountPath: "/var/run/secrets/eks"})
				o.Pods[i].Spec.Volumes = append(o.Pods[i].Spec.Volumes, corev1.Volume{Name: "aws-token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{}}})
			}
		}, health.StatusReady, health.ReasonReady},
		{"a pod ready with a container that is not", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[1].Status.ContainerStatuses[0].Ready = false
			o.Pods[1].Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
		}, health.StatusProgressing, health.ReasonReplicasNotReady},
		{"a worker with a pod not ready", worker, func(_ *health.Expectation, o *health.Observation) {
			o.Pods[0] = pod("web-a", currentRS, newImage, newHash, "10.0.0.1", false)
		}, health.StatusProgressing, health.ReasonReplicasNotReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp, obs := tc.base()
			tc.change(&exp, &obs)
			got := health.Evaluate(exp, obs)
			if got.Status != tc.status || got.Reason != tc.reason {
				t.Fatalf("got %s/%s (%s), want %s/%s", got.Status, got.Reason, got.Message, tc.status, tc.reason)
			}
			if got.Certifies(exp.Component, release) != (tc.status == health.StatusReady) {
				t.Fatalf("Certifies(%s, %v) = %v for %s", exp.Component, release, got.Certifies(exp.Component, release), got.Status)
			}
		})
	}
}

// A ready result certifies its own component and release and no other: a new release
// invalidates the readiness of the previous one, and an observation made for the previous
// release does not certify the new one.
func TestReadinessIsOfOneRelease(t *testing.T) {
	exp, obs := healthy()
	got := health.Evaluate(exp, obs)
	if !got.Certifies("web", release) {
		t.Fatalf("the healthy server does not certify its release: %+v", got)
	}
	next := health.Release{Environment: release.Environment, Epoch: release.Epoch, Revision: release.Revision + 1}
	if got.Certifies("web", next) || got.Certifies("web", health.Release{Environment: release.Environment, Epoch: release.Epoch + 1, Revision: release.Revision}) ||
		got.Certifies("web", health.Release{Environment: "env-b", Epoch: release.Epoch, Revision: release.Revision}) {
		t.Fatal("a result of one release certified another")
	}
	if got.Certifies("worker", release) {
		t.Fatal("a result of one component certified another")
	}
	exp.Release = next
	if again := health.Evaluate(exp, obs); again.Certifies("web", next) {
		t.Fatalf("an observation made for release %v certified release %v: %+v", release, next, again)
	}
}

// The release is ready only when every component it declares certifies it: a healthy server
// with its worker unavailable is not, nor a server alone, nor a result counted twice.
func TestReleaseNeedsEveryComponent(t *testing.T) {
	sexp, sobs := healthy()
	wexp, wobs := worker()
	components := []string{"web", "worker"}
	wobs.Pods[0] = pod("web-a", currentRS, newImage, newHash, "10.0.0.1", false)
	server, sick := health.Evaluate(sexp, sobs), health.Evaluate(wexp, wobs)
	if health.CertifiesAll(components, []health.Result{server, sick}, release) {
		t.Fatal("a release with its worker unavailable was certified")
	}
	if health.CertifiesAll(components, []health.Result{server}, release) {
		t.Fatal("a release was certified by its server alone")
	}
	if health.CertifiesAll(components, []health.Result{server, server}, release) {
		t.Fatal("a release was certified by its server counted twice")
	}
	if health.CertifiesAll(nil, nil, release) {
		t.Fatal("a release with no component was certified")
	}
	wobs.Pods[0] = pod("web-a", currentRS, newImage, newHash, "10.0.0.1", true)
	ready := health.Evaluate(wexp, wobs)
	if !health.CertifiesAll(components, []health.Result{ready, server}, release) {
		t.Fatalf("a release with every component ready was not certified: %+v %+v", server, ready)
	}
	if health.CertifiesAll([]string{"web", "cron"}, []health.Result{server, ready}, release) {
		t.Fatal("a release was certified with a result of a component it does not declare")
	}
	// The same epoch and revision of another environment is another release.
	other := health.Release{Environment: "env-b", Epoch: release.Epoch, Revision: release.Revision}
	wexp.Release, wobs.Evidence.TemplateApplied = other, other
	elsewhere := health.Evaluate(wexp, wobs)
	if health.CertifiesAll(components, []health.Result{server, elsewhere}, release) {
		t.Fatalf("a release was certified with the worker of another environment: %+v", elsewhere)
	}
}

// Argo CD's health checks of a Deployment (gitops-engine pkg/health, Apache-2.0), on its own
// test objects (testdata/gitops-engine, see METADATA there): what Argo CD calls Progressing is
// progressing here, what it calls Degraded or Suspended does not get there without a change.
func TestArgoCDDeploymentVerdicts(t *testing.T) {
	for _, tc := range []struct {
		file   string
		status health.Status
		reason health.Reason
	}{
		{"deployment-progressing.yaml", health.StatusProgressing, health.ReasonOldReplicasPending},
		{"deployment-degraded.yaml", health.StatusStalled, health.ReasonProgressDeadline},
		{"deployment-suspended.yaml", health.StatusStalled, health.ReasonWorkloadPaused},
	} {
		t.Run(tc.file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", "gitops-engine", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			dep := &appsv1.Deployment{}
			if err := yaml.Unmarshal(b, dep); err != nil {
				t.Fatal(err)
			}
			exp, obs := worker()
			dep.UID, exp.MinReplicas = depUID, 1
			obs.Deployment = dep
			got := health.Evaluate(exp, obs)
			if got.Status != tc.status || got.Reason != tc.reason {
				t.Fatalf("got %s/%s (%s), want %s/%s", got.Status, got.Reason, got.Message, tc.status, tc.reason)
			}
		})
	}
}
