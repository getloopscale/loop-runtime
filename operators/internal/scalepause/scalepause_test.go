// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalepause_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/scalepause"
)

// lateWrite plays the HPA controller's write of /scale (pkg/controller/podautoscaler,
// Kubernetes 1.34): the first attempt carries the scale the decision was made on; on a
// conflict it reads the scale again and retries with the same desired count. It returns the
// error of every attempt, the last one last.
func lateWrite(ctx context.Context, dep *appsv1.Deployment, decidedOn *autoscalingv1.Scale, desired int32) []error {
	var attempts []error
	scale := decidedOn.DeepCopy()
	first := true
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if !first {
			scale = &autoscalingv1.Scale{}
			if err := autoscaler.SubResource("scale").Get(ctx, dep, scale); err != nil {
				attempts = append(attempts, err)
				return err
			}
		}
		first = false
		scale.Spec.Replicas = desired
		err := autoscaler.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale))
		attempts = append(attempts, err)
		return err
	})
	return attempts
}

// readScale reads the Deployment's scale as the autoscaler.
func readScale(t *testing.T, dep *appsv1.Deployment) *autoscalingv1.Scale {
	t.Helper()
	scale := &autoscalingv1.Scale{}
	if err := autoscaler.SubResource("scale").Get(context.Background(), dep, scale); err != nil {
		t.Fatal(err)
	}
	return scale
}

// scaleAs writes the Deployment's scale to n as c, on a fresh read.
func scaleAs(c client.Client, dep *appsv1.Deployment, n int32) error {
	ctx := context.Background()
	scale := &autoscalingv1.Scale{}
	if err := c.SubResource("scale").Get(ctx, dep, scale); err != nil {
		return err
	}
	scale.Spec.Replicas = n
	return c.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale))
}

// refusedByGuard fails the test unless err is the guard's refusal.
func refusedByGuard(t *testing.T, what string, err error) {
	t.Helper()
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), scalepause.WebhookName) {
		t.Fatalf("%s: want the guard's refusal, got %v", what, err)
	}
}

// heldLateWrite starts the autoscaler's write of desired, decided on the scale it reads now,
// and returns once the write is held between its admission and its storage.
func heldLateWrite(t *testing.T, dep *appsv1.Deployment, desired int32) (release func(), done <-chan []error) {
	t.Helper()
	decidedOn := readScale(t, dep)
	held, release := holds.arm(dep.Namespace)
	t.Cleanup(release)
	out := make(chan []error, 1)
	go func() { out <- lateWrite(context.Background(), dep, decidedOn, desired) }()
	select {
	case <-held:
	case <-time.After(20 * time.Second):
		t.Fatal("the autoscaler's write never reached the hold point")
	}
	// The API server calls the validating webhooks in parallel: the write is admitted before
	// the pause only once the guard has answered it.
	key := holds.heldKey()
	deadline := time.Now().Add(20 * time.Second)
	for {
		allowed, ok := answers.answer(key)
		if ok && allowed {
			break
		}
		if ok || time.Now().After(deadline) {
			t.Fatalf("the guard did not admit the held write before the pause (answered %v, allowed %v)", ok, allowed)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return release, out
}

// The resourceVersion does not keep a paused workload paused. The autoscaler decided 3 on a
// read at 2 and its write was admitted before the pause; KEDA then scaled to the paused 0. The
// write conflicts on its resourceVersion, and the HPA's retry reads again and writes the same 3:
// only the guard refuses it.
func TestLateAutoscalerWriteCannotLeaveThePause(t *testing.T) {
	ns := environment(t, "late")
	dep, _ := served(t, ns, "web", 2)
	release, done := heldLateWrite(t, dep, 3)

	if err := pause(t, ns).Apply(context.Background(), ns, "web"); err != nil {
		t.Fatal(err)
	}
	if err := scaleAs(keda, dep, 0); err != nil {
		t.Fatalf("KEDA's write of the paused count: %v", err)
	}
	release()
	attempts := <-done

	if len(attempts) < 2 || !apierrors.IsConflict(attempts[0]) {
		t.Fatalf("the first attempt should conflict on its resourceVersion and be retried, got %v", attempts)
	}
	refusedByGuard(t, "the autoscaler's retry during the pause", attempts[len(attempts)-1])
	if n := replicasOf(t, ns, "web"); n != 0 {
		t.Fatalf("the paused deployment has %d replicas, want 0", n)
	}
}

// The certification ends the writes admitted before the pause. The workload was already at 0,
// so no write of KEDA moved its resourceVersion: the autoscaler's write of 2, admitted before
// the pause and stored after the certification, would land on the resourceVersion it carries.
// The certification's conditional write makes it conflict, and the guard refuses its retry.
func TestCertificationEndsAWriteAdmittedBeforeThePause(t *testing.T) {
	ns := environment(t, "drain")
	dep, _ := served(t, ns, "web", 0)
	release, done := heldLateWrite(t, dep, 2)

	p := pause(t, ns)
	ctx := context.Background()
	if err := p.Apply(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	if err := p.Certify(ctx, ns, "web"); err != nil {
		t.Fatalf("certify: %v", err)
	}
	release()
	attempts := <-done

	if n := replicasOf(t, ns, "web"); n != 0 {
		t.Fatalf("the certified pause has %d replicas, want 0 (attempts: %v)", n, attempts)
	}
	if len(attempts) < 2 || !apierrors.IsConflict(attempts[0]) {
		t.Fatalf("the write admitted before the pause should conflict and be retried, got %v", attempts)
	}
	refusedByGuard(t, "the autoscaler's retry after the certification", attempts[len(attempts)-1])
}

// While paused, the replicas change only to the paused count, through the scale subresource
// and through the Deployment itself, an update or a patch, whoever writes. Other changes of
// the Deployment pass, and the resume lifts the guard.
func TestPausedReplicasChangeOnlyToThePausedCount(t *testing.T) {
	ns := environment(t, "paths")
	dep, so := served(t, ns, "web", 2)
	ctx := context.Background()
	if err := pause(t, ns).Apply(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	if err := scaleAs(keda, dep, 0); err != nil {
		t.Fatalf("KEDA's write of the paused count: %v", err)
	}

	refusedByGuard(t, "a write of /scale", scaleAs(autoscaler, dep, 2))
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	two := int32(2)
	updated := dep.DeepCopy()
	updated.Spec.Replicas = &two
	refusedByGuard(t, "an update of the deployment", admin.Update(ctx, updated))
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":3}}`))
	refusedByGuard(t, "a patch of the deployment", admin.Patch(ctx, dep.DeepCopy(), patch))

	labelled := dep.DeepCopy()
	labelled.Labels = map[string]string{"tier": "web"}
	if err := admin.Update(ctx, labelled); err != nil {
		t.Fatalf("an update that keeps the replicas: %v", err)
	}

	if err := admin.Get(ctx, client.ObjectKeyFromObject(so), so); err != nil {
		t.Fatal(err)
	}
	annotations := so.GetAnnotations()
	delete(annotations, scalepause.PausedReplicasAnnotation)
	so.SetAnnotations(annotations)
	if err := admin.Update(ctx, so); err != nil {
		t.Fatal(err)
	}
	if err := scaleAs(autoscaler, dep, 2); err != nil {
		t.Fatalf("a write of /scale after the resume: %v", err)
	}
}

// The guard fails closed: a paused count it cannot read refuses the change.
func TestUnreadablePausedCountRefusesTheChange(t *testing.T) {
	ns := environment(t, "unreadable")
	dep, so := served(t, ns, "web", 2)
	ctx := context.Background()
	so.SetAnnotations(map[string]string{scalepause.PausedReplicasAnnotation: "zero"})
	if err := admin.Update(ctx, so); err != nil {
		t.Fatal(err)
	}
	refusedByGuard(t, "a write of /scale under an unreadable pause", scaleAs(autoscaler, dep, 3))
}

func TestFailedReadOfTheScaledObjectRefusesTheChange(t *testing.T) {
	ns := environment(t, "failedread")
	dep, _ := served(t, ns, "web", 2)
	scale := readScale(t, dep)
	before, after := scale.DeepCopy(), scale.DeepCopy()
	after.Spec.Replicas = 3
	req := admissionRequest(t, before, after)
	resp := scalepause.Admission{Reader: failingReader{}}.Decide(context.Background(), req)
	if resp.Allowed {
		t.Fatal("a change of replicas was admitted although the ScaledObject could not be read")
	}
}

// Outside the environments, the guard is not registered and nothing is refused.
func TestNamespacesOutsideTheEnvironmentsAreNotGuarded(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "outside"}}
	if err := admin.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	dep, so := served(t, "outside", "web", 2)
	so.SetAnnotations(map[string]string{scalepause.PausedReplicasAnnotation: "0"})
	if err := admin.Update(ctx, so); err != nil {
		t.Fatal(err)
	}
	if err := scaleAs(autoscaler, dep, 3); err != nil {
		t.Fatalf("a write of /scale outside the environments: %v", err)
	}
}

// The certification waits until the guard is registered as Webhooks describes, the
// ScaledObject is paused at zero, KEDA reports it paused and the Deployment is at zero.
func TestCertificationWaitsForEveryCondition(t *testing.T) {
	ns := environment(t, "certify")
	dep, _ := served(t, ns, "web", 2)
	ctx := context.Background()
	p := pause(t, ns)
	notYet := func(what string, err error) {
		t.Helper()
		var np *scalepause.NotPausedError
		if !errors.As(err, &np) {
			t.Fatalf("%s: want NotPausedError, got %v", what, err)
		}
	}
	notYet("before the pause", p.Certify(ctx, ns, "web"))
	if err := p.Apply(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	notYet("before KEDA scales to zero", p.Certify(ctx, ns, "web"))
	reportPaused(t, ns, "web", metav1.ConditionFalse)
	if err := scaleAs(keda, dep, 0); err != nil {
		t.Fatal(err)
	}
	notYet("before KEDA reports the pause", p.Certify(ctx, ns, "web"))
	reportPaused(t, ns, "web", metav1.ConditionTrue)

	// Each weakened registration still sends its writes to the guard, so it refuses nothing
	// the guard would admit; each lives only for its own check.
	elsewhere := *guardHooks[0].ClientConfig.URL + "/elsewhere"
	ignore := admissionregistrationv1.Ignore
	for name, weaken := range map[string]func(*admissionregistrationv1.ValidatingWebhook){
		"fails-open": func(h *admissionregistrationv1.ValidatingWebhook) { h.FailurePolicy = &ignore },
		"other-ns": func(h *admissionregistrationv1.ValidatingWebhook) {
			h.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"nothing": "matches"}}
		},
		"elsewhere": func(h *admissionregistrationv1.ValidatingWebhook) { h.ClientConfig.URL = &elsewhere },
		"conditioned": func(h *admissionregistrationv1.ValidatingWebhook) {
			h.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: "no", Expression: "false"}}
		},
		"update-only": func(h *admissionregistrationv1.ValidatingWebhook) {
			h.Rules[0].Operations = []admissionregistrationv1.OperationType{admissionregistrationv1.Update}
		},
	} {
		weakened := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		if err := admin.Get(ctx, client.ObjectKey{Name: registration}, weakened); err != nil {
			t.Fatal(err)
		}
		weakened.ObjectMeta = metav1.ObjectMeta{Name: "scalepause-test-" + name}
		weaken(&weakened.Webhooks[0])
		if err := admin.Create(ctx, weakened); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		weak := p
		weak.Registration = weakened.Name
		err := weak.Certify(ctx, ns, "web")
		if derr := admin.Delete(ctx, weakened); derr != nil {
			t.Fatal(derr)
		}
		if err == nil {
			t.Errorf("certified with registration %s", weakened.Name)
		}
	}
	absent := p
	absent.Registration = "absent"
	if err := absent.Certify(ctx, ns, "web"); err == nil {
		t.Error("certified with registration absent")
	}

	if err := p.Certify(ctx, ns, "web"); err != nil {
		t.Fatalf("certify: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	if dep.Annotations[scalepause.CertifiedAnnotation] == "" {
		t.Fatal("the certification left no write on the deployment")
	}
}

// A root created during the pause starts paused: its Deployment at zero replicas and its
// ScaledObject paused at zero. Outside a pause, the Deployment keeps what it declares.
func TestRootCreatedDuringThePauseStartsPaused(t *testing.T) {
	ns := environment(t, "create")
	ctx := context.Background()
	p := pause(t, ns)
	for _, c := range []struct {
		name     string
		paused   bool
		replicas int32
		count    string
	}{{"paused", true, 0, "0"}, {"running", false, 2, ""}} {
		dep, so := deployment(ns, c.name, 2), scaledObject(ns, c.name)
		if err := p.CreateRoot(ctx, dep, so, c.paused); err != nil {
			t.Fatal(err)
		}
		if n := replicasOf(t, ns, c.name); n != c.replicas {
			t.Errorf("%s: the deployment was created with %d replicas, want %d", c.name, n, c.replicas)
		}
		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(scalepause.ScaledObjectGVK)
		if err := admin.Get(ctx, client.ObjectKeyFromObject(so), stored); err != nil {
			t.Fatal(err)
		}
		if got := stored.GetAnnotations()[scalepause.PausedReplicasAnnotation]; got != c.count {
			t.Errorf("%s: the ScaledObject was created with paused-replicas %q, want %q", c.name, got, c.count)
		}
	}

	other := scaledObject(ns, "other")
	_ = unstructured.SetNestedField(other.Object, "web", "spec", "scaleTargetRef", "name")
	if err := scalepause.AtCreate(deployment(ns, "web", 2), other, true); err == nil {
		t.Fatal("AtCreate accepted the ScaledObject of another deployment")
	}
	wrongTarget := scaledObject(ns, "web")
	_ = unstructured.SetNestedField(wrongTarget.Object, "other", "spec", "scaleTargetRef", "name")
	if err := scalepause.AtCreate(deployment(ns, "web", 2), wrongTarget, true); err == nil {
		t.Fatal("AtCreate accepted a ScaledObject that targets another deployment")
	}
}

// While the canonical ScaledObject is paused, a Deployment is created only at the paused
// count, a Deployment deleted and created again included.
func TestDeploymentCreatedUnderAPauseStartsAtThePausedCount(t *testing.T) {
	ns := environment(t, "recreate")
	ctx := context.Background()
	dep, _ := served(t, ns, "web", 2)
	if err := pause(t, ns).Apply(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	if err := scaleAs(keda, dep, 0); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, dep); err != nil {
		t.Fatal(err)
	}
	refusedByGuard(t, "a Deployment created again at 3", admin.Create(ctx, deployment(ns, "web", 3)))
	if err := admin.Create(ctx, deployment(ns, "web", 0)); err != nil {
		t.Fatalf("a Deployment created again at the paused count: %v", err)
	}

	so := scaledObject(ns, "fresh")
	so.SetAnnotations(map[string]string{scalepause.PausedReplicasAnnotation: "0"})
	if err := admin.Create(ctx, so); err != nil {
		t.Fatal(err)
	}
	refusedByGuard(t, "a Deployment created under a paused ScaledObject", admin.Create(ctx, deployment(ns, "fresh", 1)))
}

// CreateRoot creates the ScaledObject first: when that fails, no Deployment exists outside
// the pause.
func TestRootIsNeverCreatedWithoutItsScaledObject(t *testing.T) {
	ns := environment(t, "order")
	ctx := context.Background()
	if err := admin.Create(ctx, scaledObject(ns, "web")); err != nil {
		t.Fatal(err)
	}
	err := pause(t, ns).CreateRoot(ctx, deployment(ns, "web", 2), scaledObject(ns, "web"), true)
	if !apierrors.IsAlreadyExists(errors.Unwrap(err)) {
		t.Fatalf("CreateRoot over an existing ScaledObject: want AlreadyExists, got %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Deployment was created although its ScaledObject was not: %v", err)
	}
}

// pausedAtZero brings the Deployment named web of ns to a pause certification can see: the
// ScaledObject paused at 0, KEDA reporting it and the Deployment at 0.
func pausedAtZero(t *testing.T, p scalepause.Pause, ns string, dep *appsv1.Deployment) {
	t.Helper()
	if err := p.Apply(context.Background(), ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	if err := scaleAs(keda, dep, 0); err != nil {
		t.Fatal(err)
	}
}

// A namespace the guard does not answer for is never certified, whatever its registration.
func TestCertificationNeedsTheGuardInTheNamespace(t *testing.T) {
	ns := namespaceWith(t, "uncovered", nil)
	dep, _ := served(t, ns, "web", 2)
	p := pause(t, ns)
	pausedAtZero(t, p, ns, dep)
	err := p.Certify(context.Background(), ns, "web")
	var notYet *scalepause.NotPausedError
	if err == nil || errors.As(err, &notYet) || !strings.Contains(err.Error(), "does not answer") {
		t.Fatalf("certify where the guard does not answer: want its error, got %v", err)
	}
}

// A certifying write that the API server stores as a no-op leaves the resourceVersion where
// a write admitted before the pause expects it: the certification fails.
func TestCertificationNeedsItsWriteToMoveTheResourceVersion(t *testing.T) {
	ns := namespaceWith(t, "noop", map[string]string{barrier.EnvironmentLabel: "", restoreLabel: "true"})
	dep, _ := served(t, ns, "web", 2)
	p := pause(t, ns)
	pausedAtZero(t, p, ns, dep)
	err := p.Certify(context.Background(), ns, "web")
	if err == nil || !strings.Contains(err.Error(), "did not move its resourceVersion") {
		t.Fatalf("certify with a no-op write: want the error, got %v", err)
	}
}

// The pause and its certification act only on a ScaledObject that targets the Deployment.
func TestScaledObjectOfAnotherTargetIsRefused(t *testing.T) {
	ns := environment(t, "target")
	ctx := context.Background()
	if err := admin.Create(ctx, deployment(ns, "web", 0)); err != nil {
		t.Fatal(err)
	}
	so := scaledObject(ns, "web")
	_ = unstructured.SetNestedStringMap(so.Object, map[string]string{"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout", "name": "web"}, "spec", "scaleTargetRef")
	so.SetAnnotations(map[string]string{scalepause.PausedReplicasAnnotation: "0"})
	if err := admin.Create(ctx, so); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	p := pause(t, ns)
	if err := p.Certify(ctx, ns, "web"); err == nil || !strings.Contains(err.Error(), "does not target") {
		t.Fatalf("certify through the ScaledObject of a Rollout: got %v", err)
	}
	other := scaledObject(ns, "web")
	_ = unstructured.SetNestedField(other.Object, "other", "spec", "scaleTargetRef", "name")
	if err := scalepause.AtCreate(deployment(ns, "web", 2), other, true); err == nil {
		t.Fatal("AtCreate accepted a ScaledObject that targets another deployment")
	}
	rollout := scaledObject(ns, "web")
	_ = unstructured.SetNestedField(rollout.Object, "Rollout", "spec", "scaleTargetRef", "kind")
	if err := scalepause.AtCreate(deployment(ns, "web", 2), rollout, true); err == nil {
		t.Fatal("AtCreate accepted a ScaledObject that targets a Rollout")
	}
	unannotated := scaledObject(ns, "api")
	_ = unstructured.SetNestedField(unannotated.Object, "other", "spec", "scaleTargetRef", "name")
	if err := admin.Create(ctx, unannotated); err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(ctx, ns, "api"); err == nil {
		t.Fatal("Apply paused a ScaledObject that targets another deployment")
	}
}

// A 404 on the listing, which is also the answer of a version the API no longer serves, is
// not absence: the change is refused.
func TestUnservedScaledObjectRefusesTheChange(t *testing.T) {
	ns := environment(t, "unserved")
	dep, _ := served(t, ns, "web", 2)
	scale := readScale(t, dep)
	before, after := scale.DeepCopy(), scale.DeepCopy()
	after.Spec.Replicas = 3
	resp := scalepause.Admission{Reader: notFoundReader{}}.Decide(context.Background(), admissionRequest(t, before, after))
	if resp.Allowed {
		t.Fatal("a change of replicas was admitted on a 404 from the listing of ScaledObjects")
	}
}
