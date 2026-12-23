// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scalebounds_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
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
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), scalebounds.WebhookName) {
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

	if err := chain(t, ns).Pause(context.Background(), ns, "web"); err != nil {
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

	p := chain(t, ns)
	ctx := context.Background()
	if err := p.Pause(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	if err := p.CertifyPause(ctx, ns, "web"); err != nil {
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
	if err := chain(t, ns).Pause(ctx, ns, "web"); err != nil {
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
	delete(annotations, scalebounds.PausedReplicasAnnotation)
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
	so.SetAnnotations(map[string]string{scalebounds.PausedReplicasAnnotation: "zero"})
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
	resp := scalebounds.Admission{Reader: failingReader{}}.Decide(context.Background(), req)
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
	so.SetAnnotations(map[string]string{scalebounds.PausedReplicasAnnotation: "0"})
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
	p := chain(t, ns)
	notYet := func(what string, err error) {
		t.Helper()
		var np *scalebounds.NotCertifiedError
		if !errors.As(err, &np) {
			t.Fatalf("%s: want NotCertifiedError, got %v", what, err)
		}
	}
	notYet("before the pause", p.CertifyPause(ctx, ns, "web"))
	if err := p.Pause(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	notYet("before KEDA scales to zero", p.CertifyPause(ctx, ns, "web"))
	reportPaused(t, ns, "web", metav1.ConditionFalse)
	if err := scaleAs(keda, dep, 0); err != nil {
		t.Fatal(err)
	}
	notYet("before KEDA reports the pause", p.CertifyPause(ctx, ns, "web"))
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
		// The chain webhook declares a condition of its own: another one in its place narrows it.
		"chain-conditioned": func(h *admissionregistrationv1.ValidatingWebhook) {
			h.MatchConditions = []admissionregistrationv1.MatchCondition{{Name: h.MatchConditions[0].Name, Expression: "false"}}
		},
	} {
		weakened := &admissionregistrationv1.ValidatingWebhookConfiguration{}
		if err := admin.Get(ctx, client.ObjectKey{Name: registration}, weakened); err != nil {
			t.Fatal(err)
		}
		weakened.ObjectMeta = metav1.ObjectMeta{Name: "scalebounds-test-" + name}
		hook := &weakened.Webhooks[0]
		if strings.HasPrefix(name, "chain-") {
			hook = &weakened.Webhooks[1]
		}
		weaken(hook)
		if err := admin.Create(ctx, weakened); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		weak := p
		weak.Registration = weakened.Name
		err := weak.CertifyPause(ctx, ns, "web")
		if derr := admin.Delete(ctx, weakened); derr != nil {
			t.Fatal(derr)
		}
		if err == nil {
			t.Errorf("certified with registration %s", weakened.Name)
		}
	}
	absent := p
	absent.Registration = "absent"
	if err := absent.CertifyPause(ctx, ns, "web"); err == nil {
		t.Error("certified with registration absent")
	}

	if err := p.CertifyPause(ctx, ns, "web"); err != nil {
		t.Fatalf("certify: %v", err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	if dep.Annotations[scalebounds.CertifiedAnnotation] == "" {
		t.Fatal("the certification left no write on the deployment")
	}
}

// A root created during the pause starts paused: its Deployment at zero replicas and its
// ScaledObject paused at zero. Outside a pause, the Deployment keeps what it declares.
func TestRootCreatedDuringThePauseStartsPaused(t *testing.T) {
	ns := environment(t, "create")
	ctx := context.Background()
	p := chain(t, ns)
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
		stored.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
		if err := admin.Get(ctx, client.ObjectKeyFromObject(so), stored); err != nil {
			t.Fatal(err)
		}
		if got := stored.GetAnnotations()[scalebounds.PausedReplicasAnnotation]; got != c.count {
			t.Errorf("%s: the ScaledObject was created with paused-replicas %q, want %q", c.name, got, c.count)
		}
	}

	other := scaledObject(ns, "other")
	_ = unstructured.SetNestedField(other.Object, "web", "spec", "scaleTargetRef", "name")
	if err := scalebounds.AtCreate(deployment(ns, "web", 2), other, true); err == nil {
		t.Fatal("AtCreate accepted the ScaledObject of another deployment")
	}
	wrongTarget := scaledObject(ns, "web")
	_ = unstructured.SetNestedField(wrongTarget.Object, "other", "spec", "scaleTargetRef", "name")
	if err := scalebounds.AtCreate(deployment(ns, "web", 2), wrongTarget, true); err == nil {
		t.Fatal("AtCreate accepted a ScaledObject that targets another deployment")
	}
}

// While the canonical ScaledObject is paused, the Deployment is not deleted, and a Deployment
// is created under it only at the paused count.
func TestDeploymentCreatedUnderAPauseStartsAtThePausedCount(t *testing.T) {
	ns := environment(t, "recreate")
	ctx := context.Background()
	dep, _ := served(t, ns, "web", 2)
	if err := chain(t, ns).Pause(ctx, ns, "web"); err != nil {
		t.Fatal(err)
	}
	if err := scaleAs(keda, dep, 0); err != nil {
		t.Fatal(err)
	}
	refusedByGuard(t, "the deletion of the paused Deployment", admin.Delete(ctx, dep))

	so := scaledObject(ns, "fresh")
	so.SetAnnotations(map[string]string{scalebounds.PausedReplicasAnnotation: "0"})
	if err := admin.Create(ctx, so); err != nil {
		t.Fatal(err)
	}
	refusedByGuard(t, "a Deployment created under a paused ScaledObject", admin.Create(ctx, deployment(ns, "fresh", 1)))
	if err := admin.Create(ctx, deployment(ns, "fresh", 0)); err != nil {
		t.Fatalf("a Deployment created at the paused count: %v", err)
	}
}

// CreateRoot refuses a root whose ScaledObject already exists: the Deployment would start
// under a ScaledObject it did not write.
func TestRootIsNotCreatedOverAnExistingScaledObject(t *testing.T) {
	ns := environment(t, "order")
	ctx := context.Background()
	if err := admin.Create(ctx, scaledObject(ns, "web")); err != nil {
		t.Fatal(err)
	}
	err := chain(t, ns).CreateRoot(ctx, deployment(ns, "web", 2), scaledObject(ns, "web"), true)
	if err == nil {
		t.Fatal("CreateRoot created a root over an existing ScaledObject")
	}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: ns, Name: "web"}, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Deployment was created over an existing ScaledObject: %v", err)
	}
}

// pausedAtZero brings the Deployment named web of ns to a pause certification can see: the
// ScaledObject paused at 0, KEDA reporting it and the Deployment at 0.
func pausedAtZero(t *testing.T, p scalebounds.Chain, ns string, dep *appsv1.Deployment) {
	t.Helper()
	if err := p.Pause(context.Background(), ns, "web"); err != nil {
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
	p := chain(t, ns)
	pausedAtZero(t, p, ns, dep)
	err := p.CertifyPause(context.Background(), ns, "web")
	var notYet *scalebounds.NotCertifiedError
	if err == nil || errors.As(err, &notYet) || !strings.Contains(err.Error(), "does not answer") {
		t.Fatalf("certify where the guard does not answer: want its error, got %v", err)
	}
}

// A certifying write that the API server stores as a no-op leaves the resourceVersion where
// a write admitted before the pause expects it: the certification fails.
func TestCertificationNeedsItsWriteToMoveTheResourceVersion(t *testing.T) {
	ns := namespaceWith(t, "noop", map[string]string{barrier.EnvironmentLabel: "", restoreLabel: "true"})
	dep, _ := served(t, ns, "web", 2)
	p := chain(t, ns)
	pausedAtZero(t, p, ns, dep)
	err := p.CertifyPause(context.Background(), ns, "web")
	if err == nil || !strings.Contains(err.Error(), "did not move its resourceVersion") {
		t.Fatalf("certify with a no-op write: want the error, got %v", err)
	}
}

// The pause and its certification act only on a ScaledObject that targets the Deployment.
func TestScaledObjectOfAnotherTargetIsRefused(t *testing.T) {
	// The pause's own check of the target, behind the chain's admission (chain.go), which
	// refuses these ScaledObjects in an environment. In a cell this state cannot be built: the
	// environment label is set when the namespace is created and changes for no one
	// (exclusion.TestEnvironmentLabelIsSetOnlyAtCreation). This harness registers no exclusion
	// webhook, so the test creates them first and labels the namespace afterwards.
	ns := namespaceWith(t, "target", nil)
	ctx := context.Background()
	if err := admin.Create(ctx, deployment(ns, "web", 0)); err != nil {
		t.Fatal(err)
	}
	so := scaledObject(ns, "web")
	_ = unstructured.SetNestedStringMap(so.Object, map[string]string{"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout", "name": "web"}, "spec", "scaleTargetRef")
	so.SetAnnotations(map[string]string{scalebounds.PausedReplicasAnnotation: "0"})
	if err := admin.Create(ctx, so); err != nil {
		t.Fatal(err)
	}
	unannotated := scaledObject(ns, "api")
	_ = unstructured.SetNestedField(unannotated.Object, "other", "spec", "scaleTargetRef", "name")
	if err := admin.Create(ctx, unannotated); err != nil {
		t.Fatal(err)
	}
	space := &corev1.Namespace{}
	if err := admin.Get(ctx, client.ObjectKey{Name: ns}, space); err != nil {
		t.Fatal(err)
	}
	space.Labels = map[string]string{barrier.EnvironmentLabel: ns}
	if err := admin.Update(ctx, space); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	p := chain(t, ns)
	if err := p.CertifyPause(ctx, ns, "web"); err == nil || !strings.Contains(err.Error(), "does not target") {
		t.Fatalf("certify through the ScaledObject of a Rollout: got %v", err)
	}
	other := scaledObject(ns, "web")
	_ = unstructured.SetNestedField(other.Object, "other", "spec", "scaleTargetRef", "name")
	if err := scalebounds.AtCreate(deployment(ns, "web", 2), other, true); err == nil {
		t.Fatal("AtCreate accepted a ScaledObject that targets another deployment")
	}
	oldAPI := scaledObject(ns, "web")
	_ = unstructured.SetNestedStringMap(oldAPI.Object, map[string]string{"apiVersion": "apps/v1beta2", "kind": "Deployment", "name": "web"}, "spec", "scaleTargetRef")
	if err := scalebounds.AtCreate(deployment(ns, "web", 2), oldAPI, true); err == nil {
		t.Fatal("AtCreate accepted a ScaledObject that targets another API version")
	}
	rollout := scaledObject(ns, "web")
	_ = unstructured.SetNestedField(rollout.Object, "Rollout", "spec", "scaleTargetRef", "kind")
	if err := scalebounds.AtCreate(deployment(ns, "web", 2), rollout, true); err == nil {
		t.Fatal("AtCreate accepted a ScaledObject that targets a Rollout")
	}
	if err := p.Pause(ctx, ns, "api"); err == nil {
		t.Fatal("Pause paused a ScaledObject that targets another deployment")
	}
}

// A 404 on the listing, which is also the answer of a version the API no longer serves, is
// not absence: the change is refused.
func TestUnservedScaledObjectRefusesTheChange(t *testing.T) {
	ns := environment(t, "unserved")
	obj := deployment(ns, "web", 3)
	obj.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	req := &admissionv1.AdmissionRequest{UID: "test", Operation: admissionv1.Create, Namespace: ns, Name: "web",
		Resource: metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		Object:   runtime.RawExtension{Raw: raw}}
	if resp := (scalebounds.Admission{Reader: notFoundReader{}}).Decide(context.Background(), req); resp.Allowed {
		t.Fatal("a Deployment at 3 replicas was admitted on a 404 from the listing of ScaledObjects")
	}
}

// A CREATE admitted before the pause, held until after the certification, must not bring
// the Deployment back above the paused count, whoever deletes it in between.
func TestCertificationEndsACreateAdmittedBeforeThePause(t *testing.T) {
	ns := environment(t, "heldcreate")
	dep, _ := served(t, ns, "web", 0)
	release, created := certifiedWithHeldCreate(t, ns, dep)
	refusedByGuard(t, "the deletion of the paused Deployment", admin.Delete(context.Background(), dep))
	release()
	t.Logf("held CREATE: %v", <-created)
	atZeroOrGone(t, dep)
}

// A deletion of the whole collection names no object in its request: the guard refuses it
// for the paused Deployment all the same.
func TestDeleteCollectionCannotReopenACertifiedPause(t *testing.T) {
	ns := environment(t, "collection")
	dep, _ := served(t, ns, "web", 0)
	release, created := certifiedWithHeldCreate(t, ns, dep)
	refusedByGuard(t, "the deletion of every Deployment", admin.DeleteAllOf(context.Background(), &appsv1.Deployment{}, client.InNamespace(ns)))
	release()
	t.Logf("held CREATE: %v", <-created)
	atZeroOrGone(t, dep)
}

// Removing the last finalizer of a Deployment being deleted completes its deletion without a
// second DELETE admission: the guard refuses that update while the Deployment's ScaledObject is
// there, as it refuses the DELETE. The Deployment was deleted while it had no ScaledObject.
func TestFinalizerRemovalWaitsForTheScaledObject(t *testing.T) {
	ns := environment(t, "finalizer")
	ctx := context.Background()
	dep, so := served(t, ns, "web", 0)
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	dep.Finalizers = []string{"scalebounds.test/hold"}
	if err := admin.Update(ctx, dep); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Patch(context.Background(), dep, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
	})
	if err := admin.Delete(ctx, so); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, scaledObject(ns, "web")); err != nil {
		t.Fatal(err)
	}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	dep.Finalizers = nil
	refusedByGuard(t, "the removal of the last finalizer of a Deployment under its ScaledObject", admin.Update(ctx, dep))
}

// certifiedWithHeldCreate holds another client's CREATE of dep at 3 replicas once the guard
// admitted it, then pauses and certifies dep's workload. release lets the CREATE go; created
// is its result.
func certifiedWithHeldCreate(t *testing.T, ns string, dep *appsv1.Deployment) (release func(), created <-chan error) {
	t.Helper()
	held, release := createHolds.arm(ns)
	t.Cleanup(release)
	result := make(chan error, 1)
	go func() { result <- intruder.Create(context.Background(), deployment(ns, dep.Name, 3)) }()
	select {
	case <-held:
	case <-time.After(20 * time.Second):
		t.Fatal("the CREATE never reached the hold point")
	}
	key := createHolds.heldKey()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if allowed, ok := answers.answer(key); ok && allowed {
			break
		} else if ok || time.Now().After(deadline) {
			t.Fatalf("the guard did not admit the held CREATE before the pause (answered %v)", ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
	p := chain(t, ns)
	pausedAtZero(t, p, ns, dep)
	if err := p.CertifyPause(context.Background(), ns, dep.Name); err != nil {
		t.Fatalf("certify: %v", err)
	}
	return release, result
}

// atZeroOrGone fails when a Deployment named as dep exists above 0 replicas.
func atZeroOrGone(t *testing.T, dep *appsv1.Deployment) {
	t.Helper()
	got := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKeyFromObject(dep), got); err == nil && *got.Spec.Replicas != 0 {
		t.Fatalf("the certified pause has a Deployment at %d replicas", *got.Spec.Replicas)
	}
}

// Another webhook's refusal that names the guard is not the guard's answer.
func TestCertificationRejectsAnotherWebhooksDenial(t *testing.T) {
	ns := namespaceWith(t, "denied", map[string]string{denyLabel: "true"})
	dep, _ := served(t, ns, "web", 2)
	p := chain(t, ns)
	if err := p.Pause(context.Background(), ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	if err := admin.Get(context.Background(), client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	zero := int32(0)
	dep.Spec.Replicas = &zero
	if err := admin.Update(context.Background(), dep); err != nil {
		t.Fatal(err)
	}
	if err := p.CertifyPause(context.Background(), ns, "web"); err == nil {
		t.Fatal("certified where only another webhook refuses, naming the guard")
	}
}

// The guard reads the pause of the Deployment the CREATE stores, not of the name the request
// was sent under.
func TestCreateChecksTheStoredName(t *testing.T) {
	ns := environment(t, "rename")
	so := scaledObject(ns, "web")
	so.SetAnnotations(map[string]string{scalebounds.PausedReplicasAnnotation: "0"})
	if err := admin.Create(context.Background(), so); err != nil {
		t.Fatal(err)
	}
	obj := deployment(ns, "web", 3)
	obj.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	req := &admissionv1.AdmissionRequest{UID: "test", Operation: admissionv1.Create, Namespace: ns, Name: "temporary",
		Resource: metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		Object:   runtime.RawExtension{Raw: raw}}
	if resp := (scalebounds.Admission{Reader: admin}).Decide(context.Background(), req); resp.Allowed {
		t.Fatal("a Deployment stored as web at 3 replicas was admitted under web's pause")
	}
}

// CreateRoot checks the pause on the ScaledObject as stored, not as sent.
func TestCreateRootRequiresTheStoredPause(t *testing.T) {
	ns := namespaceWith(t, "strip", map[string]string{barrier.EnvironmentLabel: "", stripLabel: "true"})
	err := chain(t, ns).CreateRoot(context.Background(), deployment(ns, "web", 2), scaledObject(ns, "web"), true)
	if err == nil {
		t.Fatal("CreateRoot succeeded although the stored ScaledObject is not paused")
	}
}

// The ScaledObject of another namespace is never read: an empty namespace is refused.
func TestEmptyNamespaceIsRefused(t *testing.T) {
	a, b := environment(t, "nsa"), environment(t, "nsb")
	ctx := context.Background()
	// No other test names a workload solo: the listing across namespaces finds one object.
	if err := admin.Create(ctx, scaledObject(b, "solo")); err != nil {
		t.Fatal(err)
	}
	if err := chain(t, a).Pause(ctx, "", "solo"); err == nil {
		t.Error("Pause with an empty namespace succeeded")
	}
	so := &unstructured.Unstructured{}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	if err := admin.Get(ctx, client.ObjectKey{Namespace: b, Name: scalebounds.ScaledObjectName("solo")}, so); err != nil {
		t.Fatal(err)
	}
	if _, paused := so.GetAnnotations()[scalebounds.PausedReplicasAnnotation]; paused {
		t.Fatal("Pause with an empty namespace paused the ScaledObject of another environment")
	}
}

// staleDeployment reads every Deployment at 0 replicas, as a read just before a write
// admitted before the pause lands would.
type staleDeployment struct{ client.Reader }

func (s staleDeployment) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := s.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if dep, ok := obj.(*appsv1.Deployment); ok {
		zero := int32(0)
		dep.Spec.Replicas = &zero
	}
	return nil
}

// A scale that moved after the read of the Deployment is a pause not certified yet.
func TestScaleThatMovedBeforeTheProbeIsNotYet(t *testing.T) {
	ns := environment(t, "moved")
	served(t, ns, "web", 1)
	p := chain(t, ns)
	if err := p.Pause(context.Background(), ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	p.Reader = staleDeployment{admin}
	err := p.CertifyPause(context.Background(), ns, "web")
	var notYet *scalebounds.NotCertifiedError
	if !errors.As(err, &notYet) {
		t.Fatalf("certify with the scale moved after the read: want NotCertifiedError, got %v", err)
	}
}

// fixedRegistration answers every read of a registration with cfg.
type fixedRegistration struct {
	client.Reader
	cfg *admissionregistrationv1.ValidatingWebhookConfiguration
}

func (f fixedRegistration) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	f.cfg.DeepCopyInto(obj.(*admissionregistrationv1.ValidatingWebhookConfiguration))
	return nil
}

// A Service address registered without a port is stored with 443: the same address.
func TestInstalledAcceptsTheDefaultServicePort(t *testing.T) {
	want := scalebounds.Webhooks(admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Namespace: "loop-runtime-system", Name: "operator"}})
	stored := &admissionregistrationv1.ValidatingWebhookConfiguration{Webhooks: scalebounds.Webhooks(admissionregistrationv1.WebhookClientConfig{})}
	port := int32(443)
	for i := range stored.Webhooks {
		stored.Webhooks[i].ClientConfig = admissionregistrationv1.WebhookClientConfig{Service: &admissionregistrationv1.ServiceReference{Namespace: "loop-runtime-system", Name: "operator", Port: &port}}
	}
	if err := scalebounds.Installed(context.Background(), fixedRegistration{cfg: stored}, "guard", want); err != nil {
		t.Fatalf("the defaulted port is not the same address: %v", err)
	}
}

// Until its ScaledObject exists, a Deployment of an environment keeps the replicas it was
// created with, through the Deployment and its scale subresource.
func TestReplicasDoNotChangeBeforeTheScaledObject(t *testing.T) {
	ns := environment(t, "noso")
	ctx := context.Background()
	dep := deployment(ns, "web", 0)
	if err := admin.Create(ctx, dep); err != nil {
		t.Fatal(err)
	}
	refusedByGuard(t, "a write of /scale before the ScaledObject", scaleAs(autoscaler, dep, 2))
	patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":3}}`))
	refusedByGuard(t, "a patch before the ScaledObject", admin.Patch(ctx, dep.DeepCopy(), patch))
	if err := admin.Create(ctx, scaledObject(ns, "web")); err != nil {
		t.Fatal(err)
	}
	if err := scaleAs(autoscaler, dep, 2); err != nil {
		t.Fatalf("a write of /scale under the ScaledObject: %v", err)
	}
}

// A ScaledObject being deleted no longer pauses: the garbage collector deletes the Deployment
// it owns in the foreground without waiting on the guard.
func TestDeletedScaledObjectEndsThePause(t *testing.T) {
	ns := environment(t, "ending")
	ctx := context.Background()
	dep, so := served(t, ns, "web", 0)
	if err := admin.Get(ctx, client.ObjectKeyFromObject(so), so); err != nil {
		t.Fatal(err)
	}
	so.SetAnnotations(map[string]string{scalebounds.PausedReplicasAnnotation: "0"})
	so.SetFinalizers([]string{"scalebounds.test/hold"})
	if err := admin.Update(ctx, so); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = admin.Patch(context.Background(), so, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
	})
	if err := admin.Delete(ctx, so); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(ctx, dep); err != nil {
		t.Fatalf("the deletion of a Deployment whose ScaledObject is being deleted: %v", err)
	}
}

// The probe takes only the guard's refusal, whose message the API server starts with the
// guard's name.
func TestCertificationRejectsADenialQuotingTheGuard(t *testing.T) {
	ns := namespaceWith(t, "quoting", map[string]string{denyLabel: "quote"})
	dep, _ := served(t, ns, "web", 2)
	p := chain(t, ns)
	if err := p.Pause(context.Background(), ns, "web"); err != nil {
		t.Fatal(err)
	}
	reportPaused(t, ns, "web", metav1.ConditionTrue)
	if err := admin.Get(context.Background(), client.ObjectKeyFromObject(dep), dep); err != nil {
		t.Fatal(err)
	}
	zero := int32(0)
	dep.Spec.Replicas = &zero
	if err := admin.Update(context.Background(), dep); err != nil {
		t.Fatal(err)
	}
	if err := p.CertifyPause(context.Background(), ns, "web"); err == nil {
		t.Fatal("certified where only another webhook refuses, quoting the guard's refusal")
	}
}

// CreateRoot checks the Deployment as stored: a mutating webhook may have raised its replicas.
func TestCreateRootRequiresTheStoredReplicas(t *testing.T) {
	ns := namespaceWith(t, "raise", map[string]string{barrier.EnvironmentLabel: "", raiseLabel: "true"})
	err := chain(t, ns).CreateRoot(context.Background(), deployment(ns, "web", 2), scaledObject(ns, "web"), true)
	if err == nil {
		t.Fatal("CreateRoot succeeded although the stored Deployment is above the paused count")
	}
}

// replacedDeployment reads every Deployment with another UID, as after a deletion and a
// creation of the same name.
type replacedDeployment struct{ client.Reader }

func (r replacedDeployment) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if dep, ok := obj.(*appsv1.Deployment); ok {
		dep.UID = "replaced"
	}
	return nil
}

// CreateRoot checks, once the ScaledObject holds it, that the Deployment is the one it created.
func TestCreateRootRequiresItsOwnDeployment(t *testing.T) {
	ns := environment(t, "replaced")
	p := chain(t, ns)
	p.Reader = replacedDeployment{admin}
	if err := p.CreateRoot(context.Background(), deployment(ns, "web", 2), scaledObject(ns, "web"), true); err == nil {
		t.Fatal("CreateRoot succeeded although the Deployment was replaced before its ScaledObject")
	}
}
