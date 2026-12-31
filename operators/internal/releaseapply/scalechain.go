// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"context"
	"errors"
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/health"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// ScaleCertifier certifies the scale chain of a workload the canonical ScaledObject scales
// (package scalebounds): the pause of a revision that pauses it, and the floor of one that
// does not. Each write it makes goes through w, the barrier's writer of the environment. A
// *scalebounds.NotCertifiedError says a condition does not hold yet; any other error is a
// failure to ask.
type ScaleCertifier interface {
	CertifyPause(ctx context.Context, w *barrier.Writer, namespace, deployment string) error
	CertifyFloor(ctx context.Context, w *barrier.Writer, namespace, deployment string) (int32, error)
	// CreateRoot creates a workload's Deployment and its canonical ScaledObject, in that
	// order, the root starting paused at zero while paused (scalebounds.Chain.CreateRoot).
	CreateRoot(ctx context.Context, w *barrier.Writer, dep *appsv1.Deployment, so *unstructured.Unstructured, paused bool) error
}

// ChainCertifier is the ScaleCertifier of a cell: scalebounds.Chain, with the registration of
// the scale guard the cell serves (barrierserver.ScaleGuardConfiguration) and the webhooks it
// must hold.
type ChainCertifier struct {
	// Reader reads from the API server, never from a cache.
	Reader       client.Reader
	Registration string
	Guard        []admissionregistrationv1.ValidatingWebhook
}

func (c ChainCertifier) chain(w *barrier.Writer) scalebounds.Chain {
	return scalebounds.Chain{Writer: w, Reader: c.Reader, Registration: c.Registration, Guard: c.Guard}
}

// CertifyPause is scalebounds.Chain.CertifyPause.
func (c ChainCertifier) CertifyPause(ctx context.Context, w *barrier.Writer, namespace, deployment string) error {
	return c.chain(w).CertifyPause(ctx, namespace, deployment)
}

// CertifyFloor is scalebounds.Chain.CertifyFloor.
func (c ChainCertifier) CertifyFloor(ctx context.Context, w *barrier.Writer, namespace, deployment string) (int32, error) {
	return c.chain(w).CertifyFloor(ctx, namespace, deployment)
}

// CreateRoot is scalebounds.Chain.CreateRoot.
func (c ChainCertifier) CreateRoot(ctx context.Context, w *barrier.Writer, dep *appsv1.Deployment, so *unstructured.Unstructured, paused bool) error {
	return c.chain(w).CreateRoot(ctx, dep, so, paused)
}

var _ ScaleCertifier = ChainCertifier{}

// pausedBy reports whether the revision pauses the component: its canonical ScaledObject, as
// this pass applied it, carries the paused count of zero. A paused count other than zero is an
// error: the API pauses at zero only.
func (c Component) pausedBy() (bool, error) {
	so := c.scaledObject()
	if so == nil {
		return false, nil
	}
	count, ok := so.GetAnnotations()[cellapi.PausedReplicasAnnotation]
	switch {
	case !ok:
		return false, nil
	case count == cellapi.PausedReplicas:
		return true, nil
	}
	return false, fmt.Errorf("ScaledObject %s pauses at %q replicas, and a revision pauses at %s only", so.GetName(), count, cellapi.PausedReplicas)
}

// scaledObject is the canonical ScaledObject of the component's Deployment among the objects
// this pass applied, or nil.
func (c Component) scaledObject() *unstructured.Unstructured {
	dep := c.Object("Deployment")
	if dep == nil {
		return nil
	}
	for _, o := range c.Objects {
		if o.GroupVersionKind() == scalebounds.ScaledObjectGVK && o.GetName() == scalebounds.ScaledObjectName(dep.GetName()) {
			return o
		}
	}
	return nil
}

// recorded is the component's entry in the status read, when it was recorded in state for
// the intent the release names now.
func (c Component) recorded(state loopruntimev1.ComponentState) bool {
	intent := c.Release.Status.Intent
	if intent == nil {
		return false
	}
	for _, s := range c.Release.Status.Components {
		if s.Name == c.Name && s.State == state && s.Epoch == intent.Epoch && s.Revision == intent.Revision && s.Generation == intent.Generation {
			return true
		}
	}
	return false
}

// pauseRuleOf is the rule of a component its revision pauses (Applier.pauseRule).
type pauseRuleOf struct{ applier *Applier }

func (r pauseRuleOf) Evaluate(ctx context.Context, c Component) (health.Result, error) {
	return r.applier.pauseRule(ctx, c)
}

// pauseRule decides the health of a component its revision pauses, whatever its role. It is
// Paused only once:
//   - every route of the component leads to the paused responder alone, through the Service
//     cellapi.PausedServiceName of the namespace, an ExternalName of cellapi.PausedExternalName;
//   - the scale chain certified the pause (ScaleCertifier.CertifyPause): the guard answers for
//     the namespace, KEDA holds the ScaledObject Paused=True at zero and the Deployment's scale
//     is zero, fenced by a write conditional on that read. Once the status records the
//     component Paused for the intent, the guard keeps the Deployment at zero for as long as
//     the ScaledObject stays as the revision applied it, and the certification is not made
//     again;
//   - no pod of the Deployment runs, one being deleted included: a pod in its grace period
//     still takes work.
//
// Until then it is Progressing, or Unknown while the operator has no scale chain.
func (a *Applier) pauseRule(ctx context.Context, c Component) (health.Result, error) {
	res := health.Result{Component: c.Name, Role: c.Role, Release: c.Health}
	set := func(s health.Status, reason health.Reason, format string, args ...any) (health.Result, error) {
		res.Status, res.Reason, res.Message = s, reason, fmt.Sprintf(format, args...)
		return res, nil
	}
	dep := c.Object("Deployment")
	if dep == nil {
		return set(health.StatusUnknown, health.ReasonWorkloadNotFound, "the revision applies no Deployment for %s", c.Name)
	}
	if a.Scale == nil {
		return set(health.StatusUnknown, health.ReasonScaleChainUnconfigured, "the revision pauses %s and the operator has no scale chain to certify the pause with", c.Name)
	}
	ns := c.Release.Namespace
	for _, r := range c.AppRoutes {
		if !routesOnlyTo(r, cellapi.PausedServiceName) {
			return set(health.StatusStalled, health.ReasonRouteNotPaused, "IngressRoute %s leads elsewhere than Service %s, the paused responder", r.GetName(), cellapi.PausedServiceName)
		}
	}
	if len(c.AppRoutes) > 0 {
		svc := &corev1.Service{}
		if err := a.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: cellapi.PausedServiceName}, svc); client.IgnoreNotFound(err) != nil {
			return health.Result{}, fmt.Errorf("read Service %s/%s: %w", ns, cellapi.PausedServiceName, err)
		} else if err != nil || svc.DeletionTimestamp != nil || svc.Spec.Type != corev1.ServiceTypeExternalName || svc.Spec.ExternalName != cellapi.PausedExternalName {
			return set(health.StatusProgressing, health.ReasonRouteNotPaused, "Service %s/%s is not an ExternalName of %s", ns, cellapi.PausedServiceName, cellapi.PausedExternalName)
		}
	}
	if !c.recorded(loopruntimev1.ComponentPaused) {
		err := a.Scale.CertifyPause(ctx, a.writer(Environment(c.Release)), ns, dep.GetName())
		var notYet *scalebounds.NotCertifiedError
		switch {
		case errors.As(err, &notYet):
			return set(health.StatusProgressing, health.ReasonPauseNotCertified, "%s", notYet.Reason)
		case err != nil:
			return health.Result{}, fmt.Errorf("certify the pause of component %s: %w", c.Name, err)
		}
	}
	if pod, err := a.runningPod(ctx, dep); err != nil {
		return health.Result{}, err
	} else if pod != "" {
		return set(health.StatusProgressing, health.ReasonPausedPodsRemain, "pod %s of Deployment %s still runs", pod, dep.GetName())
	}
	return set(health.StatusPaused, health.ReasonPaused, "Deployment %s is paused at zero and its routes lead to the paused responder", dep.GetName())
}

// runningPod is the name of a pod the Deployment's selector, as applied, selects in its
// namespace and that has not ended, or "".
func (a *Applier) runningPod(ctx context.Context, dep *unstructured.Unstructured) (string, error) {
	raw, _, err := unstructured.NestedMap(dep.Object, "spec", "selector")
	if err != nil {
		return "", fmt.Errorf("the selector of Deployment %s: %w", dep.GetName(), err)
	}
	ls := &metav1.LabelSelector{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, ls); err != nil {
		return "", fmt.Errorf("the selector of Deployment %s: %w", dep.GetName(), err)
	}
	selector, err := metav1.LabelSelectorAsSelector(ls)
	if err != nil || selector.Empty() {
		return "", fmt.Errorf("the selector of Deployment %s selects no pod set: %v", dep.GetName(), err)
	}
	var pods corev1.PodList
	if err := a.Reader.List(ctx, &pods, client.InNamespace(dep.GetNamespace()), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return "", fmt.Errorf("list the pods of Deployment %s: %w", dep.GetName(), err)
	}
	for _, p := range pods.Items {
		if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			return p.Name, nil
		}
	}
	return "", nil
}

// routesOnlyTo: every route of the IngressRoute sends requests to the Service named, and to
// nothing else.
func routesOnlyTo(ingressRoute *unstructured.Unstructured, service string) bool {
	routes, _, _ := unstructured.NestedSlice(ingressRoute.Object, "spec", "routes")
	if len(routes) == 0 {
		return false
	}
	for _, route := range routes {
		m, ok := route.(map[string]any)
		if !ok {
			return false
		}
		services, _, _ := unstructured.NestedSlice(m, "services")
		if len(services) == 0 {
			return false
		}
		for _, s := range services {
			sm, ok := s.(map[string]any)
			if !ok || sm["name"] != service || (sm["kind"] != nil && sm["kind"] != "Service") {
				return false
			}
		}
	}
	return true
}

// floorRule certifies the floor of a component its revision scales by the canonical
// ScaledObject and does not pause, before its replicas are read: the expectation's floor is
// the one the scale chain certified (ScaleCertifier.CertifyFloor), so a resume, or any change
// of the ScaledObject's bounds, is Ready only once the Deployment holds that capacity and no
// autoscaler write decided under the bounds before can land. Once the status records the
// component Ready for the intent, the guard keeps the floor for as long as the ScaledObject
// stays as the revision applied it, and the certification is not made again. It returns the
// floor, and a result when the floor is not certified.
func (a *Applier) floorRule(ctx context.Context, c Component, floor int32) (int32, *health.Result, error) {
	dep := c.Object("Deployment")
	if dep == nil || c.scaledObject() == nil || c.recorded(loopruntimev1.ComponentReady) {
		return floor, nil, nil
	}
	res := &health.Result{Component: c.Name, Role: c.Role, Release: c.Health}
	if a.Scale == nil {
		res.Status, res.Reason = health.StatusUnknown, health.ReasonScaleChainUnconfigured
		res.Message = fmt.Sprintf("a ScaledObject scales %s and the operator has no scale chain to certify its floor with", c.Name)
		return 0, res, nil
	}
	certified, err := a.Scale.CertifyFloor(ctx, a.writer(Environment(c.Release)), c.Release.Namespace, dep.GetName())
	var notYet *scalebounds.NotCertifiedError
	switch {
	case errors.As(err, &notYet):
		res.Status, res.Reason, res.Message = health.StatusProgressing, health.ReasonFloorNotCertified, notYet.Reason
		return 0, res, nil
	case err != nil:
		return 0, nil, fmt.Errorf("certify the floor of component %s: %w", c.Name, err)
	}
	return max(floor, certified), nil, nil
}

// createRoot creates the Deployment obj of a workload root its canonical ScaledObject scales,
// when the cell holds no Deployment of that name, through ScaleCertifier.CreateRoot: the
// Deployment first and its ScaledObject right after, both prepared as the pass applies them,
// so the root starts paused at zero when the revision pauses it and no pod of it starts before
// KEDA reads the pause. It reports whether it created them; the pass goes on with the next
// object, and the next pass applies both as it applies every object. Without a scale chain,
// or for any other object, it creates nothing.
func (a *Applier) createRoot(ctx context.Context, w *barrier.Writer, release *loopruntimev1.EnvironmentRelease, obj *unstructured.Unstructured,
	o celldelivery.SnapshotObject, objects []celldelivery.SnapshotObject, scaled map[string]string, owners map[string]*loopruntimev1.OwnershipRoot) (bool, error) {
	if a.Scale == nil || obj.GetKind() != "Deployment" || scaled[o.Root] != obj.GetName() {
		return false, nil
	}
	live := &appsv1.Deployment{}
	switch err := a.Reader.Get(ctx, client.ObjectKeyFromObject(obj), live); {
	case err == nil:
		return false, nil
	case !apierrors.IsNotFound(err):
		return false, fmt.Errorf("read deployment %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	var so *unstructured.Unstructured
	for _, other := range objects {
		if other.Root != o.Root || other.Manifest["kind"] != scalebounds.ScaledObjectGVK.Kind {
			continue
		}
		prepared, err := a.prepared(release, other, owners)
		if err != nil {
			return false, fmt.Errorf("%w: %w", errObjectInvalid, err)
		}
		if prepared.GetName() == scalebounds.ScaledObjectName(obj.GetName()) {
			so = prepared
		}
	}
	if so == nil {
		return false, nil
	}
	paused := so.GetAnnotations()[cellapi.PausedReplicasAnnotation] == cellapi.PausedReplicas
	dep := &appsv1.Deployment{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, dep); err != nil {
		return false, fmt.Errorf("%w: deployment %s: %w", errObjectInvalid, obj.GetName(), err)
	}
	err := a.Scale.CreateRoot(ctx, w, dep, so, paused)
	if rerr := a.resolve(ctx, Environment(release), err); rerr != nil {
		return false, rerr
	}
	if err != nil {
		return false, fmt.Errorf("create the root of deployment %s/%s: %w", obj.GetNamespace(), obj.GetName(), err)
	}
	return true, nil
}

// errObjectInvalid marks an object of the snapshot that cannot be prepared for its root's
// creation: the pass stalls on it as ReasonObjectInvalid.
var errObjectInvalid = errors.New("the object cannot be prepared")
