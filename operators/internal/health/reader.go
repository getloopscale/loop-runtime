// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package health

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reader observes one component from the API server. Client must read from the API server,
// never from a cache: a cached Deployment can be older than the generation it reports.
type Reader struct {
	Client client.Client
	// FieldOwner is the field manager of the operator's applies.
	FieldOwner string
}

// Target names the objects of one component, and the Deployment as the operator applied it.
type Target struct {
	Namespace  string
	Deployment string
	// Service is the server's Service; empty for a worker.
	Service string
	// Applied is the Deployment the operator applied for the revision, as it sent it.
	Applied *unstructured.Unstructured
}

// Read observes the component. The Deployment is read first and last: if its resourceVersion
// moved in between (a scale write, a rollout step), the observation is marked unstable and
// Evaluate decides nothing on it.
func (r Reader) Read(ctx context.Context, t Target) (Observation, error) {
	if r.Client == nil || r.FieldOwner == "" || t.Applied == nil {
		return Observation{}, errors.New("health: the reader needs a client, the operator's field manager and the applied Deployment")
	}
	var obs Observation
	first := &appsv1.Deployment{}
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Deployment}, first)
	switch {
	case apierrors.IsNotFound(err):
		return obs, nil
	case err != nil:
		return obs, fmt.Errorf("read Deployment %s/%s: %w", t.Namespace, t.Deployment, err)
	}
	obs.Deployment = first
	if obs.Evidence.TemplateApplied, err = r.templateApplied(ctx, first, t.Applied); err != nil {
		return obs, err
	}
	sets := &appsv1.ReplicaSetList{}
	if err := r.Client.List(ctx, sets, client.InNamespace(t.Namespace)); err != nil {
		return obs, fmt.Errorf("list the ReplicaSets of %s: %w", t.Namespace, err)
	}
	obs.ReplicaSets = sets.Items
	pods := &corev1.PodList{}
	if err := r.Client.List(ctx, pods, client.InNamespace(t.Namespace)); err != nil {
		return obs, fmt.Errorf("list the pods of %s: %w", t.Namespace, err)
	}
	obs.Pods = pods.Items
	if t.Service != "" {
		svc := &corev1.Service{}
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Service}, svc)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return obs, fmt.Errorf("read Service %s/%s: %w", t.Namespace, t.Service, err)
		default:
			obs.Service = svc
			slices := &discoveryv1.EndpointSliceList{}
			if err := r.Client.List(ctx, slices, client.InNamespace(t.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: t.Service}); err != nil {
				return obs, fmt.Errorf("list the EndpointSlices of Service %s/%s: %w", t.Namespace, t.Service, err)
			}
			obs.EndpointSlices = slices.Items
		}
	}
	last := &appsv1.Deployment{}
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: t.Namespace, Name: t.Deployment}, last)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return obs, fmt.Errorf("read Deployment %s/%s again: %w", t.Namespace, t.Deployment, err)
	default:
		obs.Stable = last.UID == first.UID && last.ResourceVersion == first.ResourceVersion
	}
	return obs, nil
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
