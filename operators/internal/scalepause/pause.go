// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalepause

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
)

// CertifiedAnnotation is set on a Deployment by the write that certifies its pause, to the
// resourceVersion that write was conditional on.
const CertifiedAnnotation = "runtime.getloopscale.com/pause-certified"

// NotPausedError says a pause cannot be certified yet; the caller reads again later.
type NotPausedError struct {
	Namespace, Target, Reason string
}

func (e *NotPausedError) Error() string {
	return fmt.Sprintf("scalepause: the pause of %s/%s is not certified: %s", e.Namespace, e.Target, e.Reason)
}

// Pause pauses the workloads of one environment at zero replicas and certifies it.
type Pause struct {
	// Writer sends the operator's writes through the barrier.
	Writer *barrier.Writer
	// Reader reads from the API server, never from a cache.
	Reader client.Reader
	// Registration is the ValidatingWebhookConfiguration that holds Webhooks.
	Registration string
}

// Apply pauses the workload named target at zero replicas through its canonical ScaledObject.
func (p Pause) Apply(ctx context.Context, namespace, target string) error {
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(ScaledObjectGVK)
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ScaledObjectName(target)}, so); err != nil {
		return fmt.Errorf("scalepause: read ScaledObject of %s/%s: %w", namespace, target, err)
	}
	annotations := so.GetAnnotations()
	if annotations[PausedReplicasAnnotation] == "0" {
		return nil
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[PausedReplicasAnnotation] = "0"
	so.SetAnnotations(annotations)
	if _, err := p.Writer.Update(ctx, so); err != nil {
		return fmt.Errorf("scalepause: pause ScaledObject %s/%s: %w", namespace, so.GetName(), err)
	}
	return nil
}

// Certify certifies the pause of the workload named target: the guard is registered, the
// ScaledObject is paused at zero and KEDA reports Paused=True, and the Deployment's replicas
// are zero. It then writes the Deployment conditional on the read that saw zero: an autoscaler
// write admitted before the pause carries an older resourceVersion, conflicts, and its retry
// goes through the guard, which refuses it. A NotPausedError means a condition does not hold
// yet.
func (p Pause) Certify(ctx context.Context, namespace, target string) error {
	if err := Installed(ctx, p.Reader, p.Registration); err != nil {
		return err
	}
	notYet := func(format string, args ...any) error {
		return &NotPausedError{Namespace: namespace, Target: target, Reason: fmt.Sprintf(format, args...)}
	}
	count, paused, err := PausedCount(ctx, p.Reader, namespace, target)
	if err != nil {
		return err
	}
	if !paused || count != 0 {
		return notYet("ScaledObject %s is not paused at zero", ScaledObjectName(target))
	}
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(ScaledObjectGVK)
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ScaledObjectName(target)}, so); err != nil {
		return fmt.Errorf("scalepause: read ScaledObject of %s/%s: %w", namespace, target, err)
	}
	if ok, err := pausedCondition(so); err != nil {
		return err
	} else if !ok {
		return notYet("KEDA does not report ScaledObject %s Paused=True", so.GetName())
	}
	dep := &appsv1.Deployment{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: target}, dep); err != nil {
		return fmt.Errorf("scalepause: read deployment %s/%s: %w", namespace, target, err)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		return notYet("deployment %s has %s replicas", target, show(dep.Spec.Replicas))
	}
	if dep.Annotations == nil {
		dep.Annotations = map[string]string{}
	}
	dep.Annotations[CertifiedAnnotation] = dep.ResourceVersion
	if _, err := p.Writer.Update(ctx, dep); err != nil {
		return fmt.Errorf("scalepause: certify the pause of deployment %s/%s: %w", namespace, target, err)
	}
	return nil
}

func show(n *int32) string {
	if n == nil {
		return "unset"
	}
	return strconv.Itoa(int(*n))
}

// pausedCondition reads KEDA's Paused condition.
func pausedCondition(so *unstructured.Unstructured) (bool, error) {
	conditions, _, err := unstructured.NestedSlice(so.Object, "status", "conditions")
	if err != nil {
		return false, fmt.Errorf("scalepause: ScaledObject %s/%s: %w", so.GetNamespace(), so.GetName(), err)
	}
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if ok && m["type"] == "Paused" {
			return m["status"] == string(metav1.ConditionTrue), nil
		}
	}
	return false, nil
}

// Installed checks that the configuration named registration holds the guard as Webhooks
// registers it: the same rules, the same namespaces, failing closed.
func Installed(ctx context.Context, reader client.Reader, registration string) error {
	if registration == "" {
		return errors.New("scalepause: no registration of the guard is configured")
	}
	cfg := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := reader.Get(ctx, client.ObjectKey{Name: registration}, cfg); err != nil {
		return fmt.Errorf("scalepause: read the guard's registration %s: %w", registration, err)
	}
	for _, want := range Webhooks(admissionregistrationv1.WebhookClientConfig{}) {
		found := false
		for _, got := range cfg.Webhooks {
			if got.Name != want.Name {
				continue
			}
			found = true
			if got.FailurePolicy == nil || *got.FailurePolicy != admissionregistrationv1.Fail {
				return fmt.Errorf("scalepause: webhook %s of %s does not fail closed", want.Name, registration)
			}
			if !equality.Semantic.DeepEqual(got.Rules, want.Rules) || !equality.Semantic.DeepEqual(got.NamespaceSelector, want.NamespaceSelector) {
				return fmt.Errorf("scalepause: webhook %s of %s does not select what the guard needs", want.Name, registration)
			}
			if len(got.MatchConditions) > 0 || (got.ObjectSelector != nil && (len(got.ObjectSelector.MatchLabels) > 0 || len(got.ObjectSelector.MatchExpressions) > 0)) {
				return fmt.Errorf("scalepause: webhook %s of %s narrows the writes it sees", want.Name, registration)
			}
		}
		if !found {
			return fmt.Errorf("scalepause: %s does not register webhook %s", registration, want.Name)
		}
	}
	return nil
}

// AtCreate prepares a root's Deployment and its canonical ScaledObject for their CREATE.
// While the environment is paused, the root starts paused: the ScaledObject at zero and the
// Deployment at zero replicas, so no pod of it starts before KEDA reads the pause. The
// Deployment's replicas are set in the CREATE only; the operator's later writes leave them to
// the autoscaler.
func AtCreate(dep *appsv1.Deployment, so *unstructured.Unstructured, paused bool) error {
	if so.GroupVersionKind() != ScaledObjectGVK || so.GetName() != ScaledObjectName(dep.Name) || so.GetNamespace() != dep.Namespace {
		return fmt.Errorf("scalepause: %s %s/%s is not the canonical ScaledObject of deployment %s/%s",
			so.GetKind(), so.GetNamespace(), so.GetName(), dep.Namespace, dep.Name)
	}
	target, _, err := unstructured.NestedString(so.Object, "spec", "scaleTargetRef", "name")
	if err != nil || target != dep.Name {
		return fmt.Errorf("scalepause: ScaledObject %s/%s does not target deployment %s", so.GetNamespace(), so.GetName(), dep.Name)
	}
	if !paused {
		return nil
	}
	zero := int32(0)
	dep.Spec.Replicas = &zero
	annotations := so.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[PausedReplicasAnnotation] = "0"
	so.SetAnnotations(annotations)
	return nil
}
