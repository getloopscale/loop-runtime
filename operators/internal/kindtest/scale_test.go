// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

package kindtest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
)

// scaled is an environment with a load source: a backend pod whose /metric the ScaledObjects
// of the environment's workloads read through KEDA's metrics-api trigger.
type scaled struct {
	env, ns string
	w       *barrier.Writer
	load    corev1.Pod
}

func scaledEnvironment(t *testing.T, prefix string) *scaled {
	t.Helper()
	ctx := context.Background()
	s := &scaled{env: environmentName(prefix)}
	var err error
	if s.ns, err = namespace(ctx, prefix, s.env); err != nil {
		t.Fatal(err)
	}
	if err := writes().Open(ctx, s.env, 1, s.ns); err != nil {
		t.Fatal(err)
	}
	s.w = &barrier.Writer{Client: operatorClient(t), Dynamic: dyn, Record: writes(), Environment: s.env, Generation: 1}
	if err := admin.Create(ctx, backendDeployment(t, s.ns, "load", 1)); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: s.ns, Name: "load"},
		Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "load"},
			Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080)}}},
	}
	if err := admin.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	s.load = readyPodOf(t, s.ns, "load")
	return s
}

// setLoad sets the value the load source reports to KEDA.
func (s *scaled) setLoad(t *testing.T, value int) {
	t.Helper()
	url := fmt.Sprintf("http://%s/metric?value=%d", net.JoinHostPort(s.load.Status.PodIP, "8080"), value)
	req, err := http.NewRequest(http.MethodPut, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set the load: %s", resp.Status)
	}
}

// scaledObject is the canonical ScaledObject of the Deployment named target, between min and
// three replicas on the load source.
func (s *scaled) scaledObject(target string, minReplicas int64) *unstructured.Unstructured {
	so := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"name": target},
			"minReplicaCount": minReplicas, "maxReplicaCount": int64(3),
			"pollingInterval": int64(5), "cooldownPeriod": int64(5),
			"triggers": []any{map[string]any{
				"type": "metrics-api",
				"metadata": map[string]any{
					"url":           fmt.Sprintf("http://load.%s.svc.cluster.local:8080/metric", s.ns),
					"valueLocation": "value", "targetValue": "1",
				},
			}},
		},
	}}
	so.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
	so.SetNamespace(s.ns)
	so.SetName(scalebounds.ScaledObjectName(target))
	return so
}

func (s *scaled) chain() scalebounds.Chain {
	return scalebounds.Chain{Writer: s.w, Reader: operatorAPI, Registration: scaleGuard, Guard: guardHooks}
}

func backendDeployment(t *testing.T, ns, name string, replicas int32) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "app", Image: backendImage(t), ImagePullPolicy: corev1.PullNever,
					Args:           []string{"-listen=0.0.0.0:8080"},
					ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/metric", Port: intstr.FromInt32(8080)}}},
				}}},
			},
		},
	}
}

// readyPodOf waits until a pod with label app=name is ready and returns it.
func readyPodOf(t *testing.T, ns, name string) corev1.Pod {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		pods := &corev1.PodList{}
		if err := admin.List(context.Background(), pods, client.InNamespace(ns), client.MatchingLabels{"app": name}); err != nil {
			t.Fatal(err)
		}
		for _, p := range pods.Items {
			if p.DeletionTimestamp == nil && p.Status.PodIP != "" {
				for _, c := range p.Status.Conditions {
					if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
						return p
					}
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pod of %s/%s is ready within 2 minutes", ns, name)
		}
		time.Sleep(time.Second)
	}
}

func replicasOf(t *testing.T, ns, name string) int32 {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, dep); err != nil {
		t.Fatal(err)
	}
	return *dep.Spec.Replicas
}

// eventually waits up to d for cond.
func eventually(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, d)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// The real HPA decides to scale up and its write of /scale is admitted; the pause lands and
// KEDA scales to the paused 0 before that write is stored. The write conflicts on its
// resourceVersion. KEDA 2.21 deletes the HPA of a paused ScaledObject before it writes the
// paused count (controllers/keda/scaledobject_controller.go, handlePause). The HPA controller
// retries with the same decision on a fresh read, and the guard refuses that retry. The
// workload stays at 0 and the pause is certified.
func TestLateAutoscalerWriteCannotLeaveThePause(t *testing.T) {
	ctx := context.Background()
	s := scaledEnvironment(t, "scalelate")
	if err := admin.Create(ctx, backendDeployment(t, s.ns, "web", 1)); err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(ctx, s.scaledObject("web", 1)); err != nil {
		t.Fatal(err)
	}
	hpa := "keda-hpa-" + scalebounds.ScaledObjectName("web")
	eventually(t, "KEDA derives the HPA", 2*time.Minute, func() bool {
		return admin.Get(ctx, client.ObjectKey{Namespace: s.ns, Name: hpa}, &autoscalingv2.HorizontalPodAutoscaler{}) == nil
	})

	held, release := scaleHolds.arm(s.ns)
	t.Cleanup(release)
	s.setLoad(t, 10)
	select {
	case <-held:
	case <-time.After(3 * time.Minute):
		t.Fatal("the HPA never wrote /scale for the load")
	}
	heldAt := time.Now()
	// The API server calls the validating webhooks in parallel: the write is admitted before
	// the pause only once the guard has answered it.
	key, retry := scaleHolds.heldKey()
	eventually(t, "the guard admits the held write", 20*time.Second, func() bool {
		allowed, ok := scaleRefusals.answer(key)
		if ok && !allowed {
			t.Fatalf("the guard refused the held write %s before the pause", key)
		}
		return ok
	})

	if err := s.chain().Pause(ctx, s.ns, "web"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "KEDA scales the paused workload to 0", 20*time.Second, func() bool { return replicasOf(t, s.ns, "web") == 0 })
	// The hold point answers within the 30 seconds the API server waits for it: past that,
	// the write fails on the webhook's timeout, is never retried, and the test proves nothing.
	if waited := time.Since(heldAt); waited > 25*time.Second {
		t.Fatalf("the HPA's write was held for %s, past what the API server waits for", waited)
	}
	// KEDA's write of the paused 0 is the last change of the spec the pause allows. Every
	// version stored after this read is replayed at the end, so a write off 0 shows even if
	// something wrote 0 again after it.
	paused := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKey{Namespace: s.ns, Name: "web"}, paused); err != nil {
		t.Fatal(err)
	}
	before := scaleRefusals.count()
	release()
	// The held write goes on to storage only once the API server has the hold point's answer;
	// until then neither a deleted HPA nor 0 replicas say anything about it.
	select {
	case <-scaleHolds.heldAnswered():
	case <-time.After(10 * time.Second):
		t.Fatal("the hold point did not answer the held write after its release")
	}

	// A retry asks for the same replicas of the same workload, with the resourceVersion of
	// the read after the conflict, not the held one. The test requires the retry and the
	// guard's refusal of it. KEDA 2.21 deletes the HPA of a paused ScaledObject, and an HPA
	// controller that no longer lists it would not retry; in every kind run of the job since
	// 2026-12-24 the retry came anyway (#1381). If that changes, the test fails here with the
	// HPA's state, instead of passing without having seen the guard refuse.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		// The replicas are read first: a retry stored by then was admitted, and its answer
		// was kept before the API server received it.
		n := replicasOf(t, s.ns, "web")
		refused := false
		for _, r := range scaleRefusals.since(before) {
			if r.Retry == retry && r.Key != key {
				if r.Allowed {
					t.Fatalf("the guard admitted the HPA's retry %s during the pause", r.Key)
				}
				refused = true
				break
			}
		}
		if refused {
			break
		}
		if n != 0 {
			t.Fatalf("the paused workload left 0 for %d replicas", n)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the guard refuses the HPA's retry: not within 30s; %s", hpaState(t, s.ns, hpa))
		}
	}
	// The guard refused the retry, and refuses every later change off 0 while the pause holds.
	if n := replicasOf(t, s.ns, "web"); n != 0 {
		t.Fatalf("the paused workload has %d replicas", n)
	}
	// A pause that never certifies says which condition stayed false, and what wrote the
	// Deployment: the replicas alone do not tell a late write from a slow controller.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		err := s.chain().CertifyPause(ctx, s.ns, "web")
		if err == nil {
			break
		}
		var notYet *scalebounds.NotCertifiedError
		if !errors.As(err, &notYet) {
			t.Fatalf("certify: %v", err)
		}
		// The workload stays at 0 for as long as the pause holds, not only until the HPA's
		// retry is answered: a write stored after that check leaves the certification waiting
		// on replicas that are not 0, and the failure says so, with the writer.
		if n := replicasOf(t, s.ns, "web"); n != 0 {
			t.Fatalf("the paused workload left 0 for %d replicas before the pause was certified; %s", n, deploymentWriters(t, s.ns, "web"))
		}
		if time.Now().After(deadline) {
			t.Fatalf("the pause is certified: not within 1m0s: %v; the Deployment has %d replicas; %s",
				err, replicasOf(t, s.ns, "web"), deploymentWriters(t, s.ns, "web"))
		}
	}
	// The generation is no witness here: the certifying write sets an annotation, and the API
	// server raises a Deployment's generation on an annotation change too
	// (pkg/registry/apps/deployment/strategy.go, PrepareForUpdate). Each stored version is.
	for _, v := range versionsSince(t, paused) {
		if !equality.Semantic.DeepEqual(v.Spec, paused.Spec) {
			t.Fatalf("version %s of the Deployment changed the paused spec (replicas %d): a write off the paused 0 was stored; %s",
				v.ResourceVersion, *v.Spec.Replicas, deploymentWriters(t, s.ns, "web"))
		}
	}
}

// hpaState says whether the HPA ns/name exists, and if so whether it is being deleted.
func hpaState(t *testing.T, ns, name string) string {
	t.Helper()
	h := &autoscalingv2.HorizontalPodAutoscaler{}
	err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, h)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Sprintf("HPA %s/%s is gone", ns, name)
	case err != nil:
		t.Fatalf("read the HPA %s/%s: %v", ns, name, err)
	case h.DeletionTimestamp != nil:
		return fmt.Sprintf("HPA %s/%s is being deleted since %s, finalizers %v", ns, name, h.DeletionTimestamp.UTC().Format(time.RFC3339), h.Finalizers)
	}
	return fmt.Sprintf("HPA %s/%s exists, not deleted", ns, name)
}

// versionsSince replays every version of dep stored after the one read, up to the current
// one, from a watch started at the read's resourceVersion. The test lasts minutes, well
// within the window the API server keeps for a watch to resume from.
func versionsSince(t *testing.T, dep *appsv1.Deployment) []appsv1.Deployment {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	current := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), current); err != nil {
		t.Fatal(err)
	}
	if current.ResourceVersion == dep.ResourceVersion {
		return nil
	}
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	w, err := kube.AppsV1().Deployments(dep.Namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector:   fields.OneTermEqualSelector("metadata.name", dep.Name).String(),
		ResourceVersion: dep.ResourceVersion,
	})
	if err != nil {
		t.Fatalf("watch deployment %s/%s from %s: %v", dep.Namespace, dep.Name, dep.ResourceVersion, err)
	}
	defer w.Stop()
	var versions []appsv1.Deployment
	for ev := range w.ResultChan() {
		switch ev.Type {
		case watch.Bookmark:
			continue
		case watch.Modified:
		default:
			t.Fatalf("watch deployment %s/%s from %s: %s event %v", dep.Namespace, dep.Name, dep.ResourceVersion, ev.Type, ev.Object)
		}
		v, ok := ev.Object.(*appsv1.Deployment)
		if !ok {
			t.Fatalf("watch deployment %s/%s: event object %T", dep.Namespace, dep.Name, ev.Object)
		}
		versions = append(versions, *v)
		if v.ResourceVersion == current.ResourceVersion {
			return versions
		}
	}
	t.Fatalf("the watch of deployment %s/%s ended before version %s: %v", dep.Namespace, dep.Name, current.ResourceVersion, ctx.Err())
	return nil
}

// deploymentWriters says who last wrote the Deployment: its replicas and each manager's last
// write, by operation, subresource and time.
func deploymentWriters(t *testing.T, ns, name string) string {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, dep); err != nil {
		t.Fatal(err)
	}
	out := fmt.Sprintf("replicas %d, generation %d, observed %d; writers:", *dep.Spec.Replicas, dep.Generation, dep.Status.ObservedGeneration)
	for _, f := range dep.ManagedFields {
		at := ""
		if f.Time != nil {
			at = f.Time.UTC().Format(time.RFC3339)
		}
		out += fmt.Sprintf(" [%s %s %s %s]", f.Manager, f.Operation, f.Subresource, at)
	}
	return out
}

// A root created during the pause never starts: KEDA reads its ScaledObject paused from the
// first reconcile and never scales its Deployment, created at 0, up to its minimum.
func TestRootCreatedDuringThePauseNeverStarts(t *testing.T) {
	ctx := context.Background()
	s := scaledEnvironment(t, "scalecreate")
	s.setLoad(t, 10)
	dep, so := backendDeployment(t, s.ns, "web", 1), s.scaledObject("web", 1)
	if err := s.chain().CreateRoot(ctx, dep, so, true); err != nil {
		t.Fatal(err)
	}
	// KEDA reports the pause once it has read the ScaledObject; from then on it runs no scale
	// loop for it, and the guard refuses any change off 0. Without the pause, KEDA activates
	// the workload from 0 to its minimum on the load.
	eventually(t, "KEDA reports the ScaledObject paused", 2*time.Minute, func() bool {
		stored := &unstructured.Unstructured{}
		stored.SetGroupVersionKind(scalebounds.ScaledObjectGVK)
		if err := admin.Get(ctx, client.ObjectKeyFromObject(so), stored); err != nil {
			t.Fatal(err)
		}
		if n := replicasOf(t, s.ns, "web"); n != 0 {
			t.Fatalf("the root created during the pause has %d replicas", n)
		}
		conditions, _, _ := unstructured.NestedSlice(stored.Object, "status", "conditions")
		for _, c := range conditions {
			if m, ok := c.(map[string]any); ok && m["type"] == "Paused" && m["status"] == "True" {
				return true
			}
		}
		return false
	})
	// Every change of a Deployment's spec moves its generation: at 1, its replicas never left
	// the 0 it was created with, whatever a sampled read could have missed.
	stored := &appsv1.Deployment{}
	if err := admin.Get(ctx, client.ObjectKeyFromObject(dep), stored); err != nil {
		t.Fatal(err)
	}
	if stored.UID != dep.UID {
		t.Fatalf("the root created during the pause was replaced: UID %s, created %s", stored.UID, dep.UID)
	}
	if *stored.Spec.Replicas != 0 || stored.Generation != 1 {
		t.Fatalf("the root created during the pause has %d replicas at generation %d", *stored.Spec.Replicas, stored.Generation)
	}
}

// KEDA's admission reads the Deployment a ScaledObject with a CPU trigger targets: CreateRoot
// creates the Deployment first, so such a root is created at all.
func TestRootWithACPUTriggerIsCreated(t *testing.T) {
	ctx := context.Background()
	s := scaledEnvironment(t, "scalecpu")
	dep := backendDeployment(t, s.ns, "web", 1)
	dep.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi"),
	}
	so := s.scaledObject("web", 1)
	if err := unstructured.SetNestedSlice(so.Object, []any{map[string]any{
		"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "50"},
	}}, "spec", "triggers"); err != nil {
		t.Fatal(err)
	}
	if err := s.chain().CreateRoot(ctx, dep, so, false); err != nil {
		t.Fatalf("CreateRoot of a root with a CPU trigger: %v", err)
	}
}
