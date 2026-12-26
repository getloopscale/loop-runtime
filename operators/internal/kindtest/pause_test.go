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
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/pausedpage"
	"github.com/getloopscale/loop-runtime/operators/internal/pausing"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/operators/internal/scaletozero"
)

// The paused responder, as install.sh installs it from the chart.
const (
	pausedNamespace    = "loop-runtime-system"
	pausedSelector     = "app.kubernetes.io/name=loop-runtime-paused"
	pausedExternalName = "loop-runtime-paused.loop-runtime-system.svc.cluster.local"
	pausedPort         = "8080"
)

// pausedService is the ExternalName Service of a namespace that leads to the paused responder.
func pausedService(t *testing.T, ns string) {
	t.Helper()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "paused"},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: pausedExternalName,
			Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080)}}},
	}
	if err := admin.Create(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
}

// pausedProbe asks every ready pod of the responder for the paused page.
func pausedProbe(ctx context.Context) error {
	kube, err := kubernetes.NewForConfig(adminCfg)
	if err != nil {
		return err
	}
	pods, err := kube.CoreV1().Pods(pausedNamespace).List(ctx, metav1.ListOptions{LabelSelector: pausedSelector})
	if err != nil {
		return err
	}
	answered := 0
	for _, p := range pods.Items {
		if p.Status.PodIP == "" || p.DeletionTimestamp != nil {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(p.Status.PodIP, pausedPort)+"/", nil)
		if err != nil {
			return err
		}
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(pausedpage.StateHeader) != "paused" {
			return fmt.Errorf("paused responder pod %s answered %d with state %q", p.Name, resp.StatusCode, resp.Header.Get(pausedpage.StateHeader))
		}
		answered++
	}
	if answered == 0 {
		return fmt.Errorf("no pod matching %s in %s has an address", pausedSelector, pausedNamespace)
	}
	return nil
}

func pausingApp(app scaletozero.App) pausing.App {
	return pausing.App{Namespace: app.Namespace, Name: app.Name, IngressRoute: app.IngressRoute,
		EntryPoint: app.EntryPoint, Paused: "paused", Interceptor: app.Interceptor}
}

// isPaused tells whether the app's canonical ScaledObject carries the pause.
func isPaused(t *testing.T, ns, name string) bool {
	t.Helper()
	so, err := scalebounds.ScaledObjectOf(context.Background(), admin, ns, name)
	if err != nil || so == nil {
		t.Fatalf("read the ScaledObject of %s/%s: %v", ns, name, err)
	}
	_, paused := so.GetAnnotations()[scalebounds.PausedReplicasAnnotation]
	return paused
}

func deploymentOf(t *testing.T, ns, name string) *appsv1.Deployment {
	t.Helper()
	dep := &appsv1.Deployment{}
	if err := admin.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, dep); err != nil {
		t.Fatal(err)
	}
	return dep
}

// pausedAnswer requests the app through Traefik and fails unless the paused page answers at
// once: a request the interceptor held for a wake would run into the client's timeout.
func pausedAnswer(t *testing.T, host string) {
	t.Helper()
	resp, body := throughTraefik(t, host, "/", nil, 15*time.Second)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(pausedpage.StateHeader) != "paused" ||
		resp.Header.Get("Retry-After") != "60" || !strings.Contains(body, "paused") {
		t.Fatalf("the paused app %s answered %d %q with state %q and Retry-After %q, want the paused page",
			host, resp.StatusCode, body, resp.Header.Get(pausedpage.StateHeader), resp.Header.Get("Retry-After"))
	}
}

// Two servers pause behind the paused page and resume: web at three replicas on its own
// Service, idle at HTTP at zero on the interceptor. Each pause moves the route to the paused
// responder once it answers, waits until every router serves it, and only then pauses the
// ScaledObject and certifies the zero. A request to a paused app gets 503 with the paused
// state at once, from the responder: it neither reaches the interceptor, which would hold it
// for a wake the pause refuses, nor starts a pod. Resume brings web back to its three replicas
// before its route goes back to its Service, and idle back to the interceptor, which wakes it.
func TestPauseAnswersThePausedPageAndResumeRestoresTheScale(t *testing.T) {
	s := scaledEnvironment(t, "pause")
	pausedService(t, s.ns)
	webHost, idleHost := hostOf("pause-web"), hostOf("pause-idle")
	webZero, _ := fixedServer(t, s, "web", webHost, 3)
	idleZero, _ := fixedServer(t, s, "idle", idleHost, 1)
	eventually(t, "web runs its three replicas", 2*time.Minute, func() bool { return deploymentOf(t, s.ns, "web").Status.ReadyReplicas == 3 })
	zero := scaletozero.Mode{Writer: s.w, Reader: operatorAPI, Chain: s.chain(), Routers: operatorRouters(t), Probe: interceptorProbe, Pending: interceptorPending}
	drive(t, "idle enters HTTP at zero", 5*time.Minute, func(ctx context.Context) (bool, error) { return zero.Enter(ctx, idleZero) })
	eventually(t, "KEDA takes idle to zero", 3*time.Minute, func() bool { return replicasOf(t, s.ns, "idle") == 0 })

	web, idle := pausingApp(webZero), pausingApp(idleZero)
	real := pausing.Mode{Writer: s.w, Reader: operatorAPI, Chain: s.chain(), Routers: operatorRouters(t), PausedProbe: pausedProbe,
		InterceptorProbe: func(ctx context.Context, app pausing.App) error {
			return interceptorProbe(ctx, map[string]scaletozero.App{"web": webZero, "idle": idleZero}[app.Name])
		}}

	// The route waits for the responder, and the pause for every router to serve the route.
	noResponder := real
	noResponder.PausedProbe = func(context.Context) error { return errors.New("the test holds the paused responder out") }
	hold(t, 3, func(ctx context.Context) error { _, err := noResponder.Pause(ctx, web); return err }, func() error {
		if svc := routedService(t, s.ns, "web"); svc != "web" {
			return fmt.Errorf("the route moved to %s before the paused responder answered", svc)
		}
		return nil
	})
	noRouters := real
	noRouters.Routers = holding{real.Routers, "paused"}
	pauseHeld := func(ctx context.Context) error { _, err := noRouters.Pause(ctx, web); return err }
	drive(t, "move web's route to the paused responder", 2*time.Minute, func(ctx context.Context) (bool, error) {
		err := pauseHeld(ctx)
		return routedService(t, s.ns, "web") == "paused", err
	})
	hold(t, 3, pauseHeld, func() error {
		if isPaused(t, s.ns, "web") {
			return errors.New("web's ScaledObject was paused while no router served the paused page")
		}
		return nil
	})

	for _, app := range []pausing.App{idle, web} {
		drive(t, "pause "+app.Name, 3*time.Minute, func(ctx context.Context) (bool, error) { return real.Pause(ctx, app) })
		dep := deploymentOf(t, s.ns, app.Name)
		if dep.Annotations[scalebounds.CertifiedAnnotation] == "" || *dep.Spec.Replicas != 0 {
			t.Fatalf("the pause of %s reported done with %d replicas and certification %q", app.Name, *dep.Spec.Replicas, dep.Annotations[scalebounds.CertifiedAnnotation])
		}
		if svc := routedService(t, s.ns, app.Name); svc != "paused" {
			t.Fatalf("paused %s is routed to %s", app.Name, svc)
		}
	}

	// idle first: through the interceptor, its request would wait for a wake.
	paused := deploymentOf(t, s.ns, "idle")
	pausedAnswer(t, idleHost)
	pausedAnswer(t, webHost)
	eventually(t, "web's pods are gone", 2*time.Minute, func() bool {
		pods := &corev1.PodList{}
		return admin.List(context.Background(), pods, client.InNamespace(s.ns), client.MatchingLabels{"app": "web"}) == nil && len(pods.Items) == 0
	})
	// Long enough for the add-on's scaler, which pushes a request at once, and a KEDA poll.
	time.Sleep(20 * time.Second)
	for _, v := range versionsSince(t, paused) {
		if *v.Spec.Replicas != 0 {
			t.Fatalf("a request to paused idle scaled it to %d (%s)", *v.Spec.Replicas, deploymentWriters(t, s.ns, "idle"))
		}
	}
	pods := &corev1.PodList{}
	if err := admin.List(context.Background(), pods, client.InNamespace(s.ns), client.MatchingLabels{"app": "idle"}); err != nil || len(pods.Items) != 0 {
		t.Fatalf("paused idle runs %d pods after its request: %v", len(pods.Items), err)
	}

	// web's route goes back to its Service only with its three replicas available.
	driveChecked(t, "resume web", 5*time.Minute, func(ctx context.Context) (bool, error) { return real.Resume(ctx, web, "web") }, func() error {
		if svc := routedService(t, s.ns, "web"); svc == "web" {
			if dep := deploymentOf(t, s.ns, "web"); dep.Status.AvailableReplicas < 3 {
				return fmt.Errorf("web's route went back to its Service with %d replicas available, want 3", dep.Status.AvailableReplicas)
			}
		}
		return nil
	})
	if isPaused(t, s.ns, "web") {
		t.Fatal("resumed web's ScaledObject still carries the pause")
	}
	if resp, body := throughTraefik(t, webHost, "/", nil, time.Minute); resp.StatusCode != http.StatusOK || body != "ok\n" {
		t.Fatalf("resumed web answered %d %q, want its own 200 ok", resp.StatusCode, body)
	}
	if n := deploymentOf(t, s.ns, "web").Status.ReadyReplicas; n != 3 {
		t.Fatalf("resumed web runs %d ready replicas, want the three it ran before the pause", n)
	}

	// idle has a minimum of 0: its Service would get the route with no replica behind it.
	refused := false
	for i := 0; i < 10 && !refused; i++ {
		_, err := real.Resume(context.Background(), idle, "idle")
		refused = err != nil && strings.Contains(err.Error(), "with a minimum of 0")
		time.Sleep(time.Second)
	}
	if !refused || routedService(t, s.ns, "idle") != "paused" {
		t.Fatalf("resuming idle to its Service was not refused (route on %s)", routedService(t, s.ns, "idle"))
	}
	drive(t, "resume idle", 5*time.Minute, func(ctx context.Context) (bool, error) { return real.Resume(ctx, idle, "interceptor") })
	if resp, body := throughTraefik(t, idleHost, "/", nil, 3*time.Minute); resp.StatusCode != http.StatusOK || body != "ok\n" {
		t.Fatalf("resumed idle answered %d %q, want its own 200 ok, woken by the interceptor", resp.StatusCode, body)
	}
}
