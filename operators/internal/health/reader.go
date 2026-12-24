// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package health

import (
	"context"
	"errors"
	"fmt"
	"maps"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reader observes one component from the API server. Client must read from the API server,
// never from a cache: a cached object can be older than the state it is compared with. The
// identity behind Client needs get and list on deployments, replicasets, pods, services and
// discovery.k8s.io endpointslices, and patch on deployments for the dry run.
type Reader struct {
	Client client.Client
	// FieldOwner is the field manager of the operator's applies.
	FieldOwner string
}

// Target names the objects of one component, and the Deployment as the operator applied it
// for a release.
type Target struct {
	Namespace  string
	Deployment string
	// Service is the server's Service; empty for a worker.
	Service string
	// Release is the release Applied belongs to.
	Release Release
	// Applied is the Deployment the operator applied for Release, as it sent it.
	Applied *unstructured.Unstructured
}

// snapshot is one read of every object of a component.
type snapshot struct {
	deployment *appsv1.Deployment
	sets       []appsv1.ReplicaSet
	pods       []corev1.Pod
	service    *corev1.Service
	slices     []discoveryv1.EndpointSlice
}

// version is what a later read compares: an object's UID and resourceVersion.
type version struct {
	uid types.UID
	rv  string
}

// versions maps each object of the component read, by kind and name, to its version. The
// component's objects are its Deployment and Service, the EndpointSlices of the Service, the
// ReplicaSets the Deployment controls or could adopt (its selector matches their template),
// and the pods the Deployment selects or one of its ReplicaSets controls: the objects of
// another component of the namespace changing do not make this one's reads differ.
func (s snapshot) versions() map[string]version {
	v := map[string]version{}
	if s.deployment == nil {
		return v
	}
	dep := s.deployment
	v["deployment/"+dep.Name] = version{dep.UID, dep.ResourceVersion}
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		// Without a selector nothing tells the component's objects from others': all count.
		selector = labels.Everything()
	}
	for _, o := range s.sets {
		if controlledBy(o.OwnerReferences, dep.UID) || selector.Matches(labels.Set(o.Spec.Template.Labels)) {
			v["replicaset/"+o.Name] = version{o.UID, o.ResourceVersion}
		}
	}
	for _, o := range s.pods {
		if ofDeployment(o, dep, s.sets, selector) {
			v["pod/"+o.Name] = version{o.UID, o.ResourceVersion}
		}
	}
	if s.service != nil {
		v["service/"+s.service.Name] = version{s.service.UID, s.service.ResourceVersion}
	}
	for _, o := range s.slices {
		v["endpointslice/"+o.Name] = version{o.UID, o.ResourceVersion}
	}
	return v
}

// Read observes the component. It reads every object twice, the dry run between the two
// reads; the Kubernetes API has no transaction across objects, but an object read at the same
// resourceVersion twice did not change between the two reads, so when every object did and
// none came or went, all of them were in the state read at the moment the first read ended.
// Anything else marks the observation unstable, and Evaluate decides nothing on it.
func (r Reader) Read(ctx context.Context, t Target) (Observation, error) {
	if r.Client == nil || r.FieldOwner == "" || t.Applied == nil || !t.Release.valid() {
		return Observation{}, errors.New("health: the reader needs a client, the operator's field manager, a release and the Deployment applied for it")
	}
	first, err := r.read(ctx, t)
	if err != nil || first.deployment == nil {
		return Observation{}, err
	}
	obs := Observation{Deployment: first.deployment, ReplicaSets: first.sets, Pods: first.pods, Service: first.service, EndpointSlices: first.slices}
	applied, err := r.templateApplied(ctx, first.deployment, t.Applied)
	if err != nil {
		return Observation{}, err
	}
	if applied {
		obs.Evidence.TemplateApplied = t.Release
	}
	second, err := r.read(ctx, t)
	if err != nil {
		return Observation{}, err
	}
	obs.Stable = maps.Equal(first.versions(), second.versions())
	return obs, nil
}

func (r Reader) read(ctx context.Context, t Target) (snapshot, error) {
	var s snapshot
	dep := &appsv1.Deployment{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Deployment}, dep)
	switch {
	case apierrors.IsNotFound(err):
		return s, nil
	case err != nil:
		return s, fmt.Errorf("read Deployment %s/%s: %w", t.Namespace, t.Deployment, err)
	}
	s.deployment = dep
	sets := &appsv1.ReplicaSetList{}
	if err := r.Client.List(ctx, sets, client.InNamespace(t.Namespace)); err != nil {
		return s, fmt.Errorf("list the ReplicaSets of %s: %w", t.Namespace, err)
	}
	s.sets = sets.Items
	pods := &corev1.PodList{}
	if err := r.Client.List(ctx, pods, client.InNamespace(t.Namespace)); err != nil {
		return s, fmt.Errorf("list the pods of %s: %w", t.Namespace, err)
	}
	s.pods = pods.Items
	if t.Service == "" {
		return s, nil
	}
	svc := &corev1.Service{}
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Service}, svc)
	switch {
	case apierrors.IsNotFound(err):
		return s, nil
	case err != nil:
		return s, fmt.Errorf("read Service %s/%s: %w", t.Namespace, t.Service, err)
	}
	s.service = svc
	slices := &discoveryv1.EndpointSliceList{}
	if err := r.Client.List(ctx, slices, client.InNamespace(t.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: t.Service}); err != nil {
		return s, fmt.Errorf("list the EndpointSlices of Service %s/%s: %w", t.Namespace, t.Service, err)
	}
	s.slices = slices.Items
	return s, nil
}

// templateApplied asks the API server whether applying the operator's Deployment again would
// change it: a dry run of the same apply, with the same field manager, that leaves the
// generation where it is changed nothing in the spec. This is the server-side diff Argo CD and
// Flux use for drift; the API server does the defaulting and the merge, so nothing here
// compares a rendered template with a defaulted one. A conflict means another manager took a
// field the operator applied. A field only another manager set (a container added beside the
// operator's) is not the operator's to apply and does not show here: the admission of the
// cell's writers (§6.1 of the design) is what keeps other writers off the workload.
func (r Reader) templateApplied(ctx context.Context, live *appsv1.Deployment, applied *unstructured.Unstructured) (bool, error) {
	probe := applied.DeepCopy()
	probe.SetResourceVersion("")
	err := r.Client.Apply(ctx, client.ApplyConfigurationFromUnstructured(probe), client.FieldOwner(r.FieldOwner), client.DryRunAll)
	switch {
	case apierrors.IsConflict(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("dry-run apply of Deployment %s/%s: %w", live.Namespace, live.Name, err)
	}
	return probe.GetUID() == live.UID && probe.GetGeneration() == live.Generation, nil
}
