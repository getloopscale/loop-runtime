// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

// router is one router pod as the probe sees it: a TLS server that answers each request with
// the next of its answers, the last one repeated, and keeps the Host and SNI it got.
type router struct {
	mu      sync.Mutex
	answers []routerAnswer
	asked   int
	hosts   []string
	sni     []string
	srv     *httptest.Server
}

type routerAnswer struct {
	status   int
	revision string // "" writes no header
}

func newRouter(t *testing.T, answers ...routerAnswer) *router {
	t.Helper()
	r := &router{answers: answers}
	r.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		a := r.answers[min(r.asked, len(r.answers)-1)]
		r.asked++
		r.hosts = append(r.hosts, req.Host)
		r.sni = append(r.sni, req.TLS.ServerName)
		r.mu.Unlock()
		if a.revision != "" {
			w.Header().Set(routes.RevisionHeader, a.revision)
		}
		w.WriteHeader(a.status)
	}))
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	return r
}

func served(revision int64) routerAnswer {
	return routerAnswer{status: http.StatusOK, revision: strconv.FormatInt(revision, 10)}
}

// probeOf is a Prober over router pods, one per router given, each forwarded to its router's
// server; a nil router is a pod with no address.
func probeOf(t *testing.T, consecutive int, routers ...*router) routes.Prober {
	t.Helper()
	kube := fake.NewClientset()
	byPod := map[string]string{}
	for i, r := range routers {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "traefik-" + strconv.Itoa(i), Namespace: "traefik", Labels: map[string]string{"app": "traefik"}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		if r != nil {
			pod.Status.PodIP = "10.0.0." + strconv.Itoa(i+1)
			byPod[pod.Name] = r.srv.Listener.Addr().String()
		}
		if _, err := kube.CoreV1().Pods("traefik").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return routes.Prober{
		Kube: kube, Namespace: "traefik", Selector: "app=traefik", Port: "8443", Consecutive: consecutive,
		Forward: func(_ context.Context, pod corev1.Pod) (string, func(), error) {
			to, ok := byPod[pod.Name]
			if !ok {
				return "", nil, errors.New("no router pod " + pod.Name)
			}
			return to, func() {}, nil
		},
	}
}

var route = routes.Served{Namespace: "app", Hosts: []string{"web.apps.example.com", "api.example.org"}, Revision: 2}

func notConverged(t *testing.T, err error, what string) {
	t.Helper()
	if !errors.Is(err, routes.ErrNotConverged) {
		t.Fatalf("%s: the probe answered %v, want ErrNotConverged", what, err)
	}
}

// Every router pod serving every host from the instance, the number of times in a row asked,
// is a route that converged; each request named the host as Host and as SNI.
func TestEveryRouterServingTheInstanceConverges(t *testing.T) {
	a, b := newRouter(t, served(2)), newRouter(t, served(2))
	if err := probeOf(t, 3, a, b).Serves(context.Background(), route); err != nil {
		t.Fatalf("both routers serve revision 2: %v", err)
	}
	for name, r := range map[string]*router{"first": a, "second": b} {
		if r.asked != 6 {
			t.Fatalf("the %s router was asked %d times, want 3 per host", name, r.asked)
		}
		for i := range r.hosts {
			if want := route.Hosts[i/3]; r.hosts[i] != want || r.sni[i] != want {
				t.Fatalf("request %d to the %s router had Host %q and SNI %q, want %q", i, name, r.hosts[i], r.sni[i], want)
			}
		}
	}
}

// One router pod still on the old instance is a route that did not converge, however many
// answers the other pods give.
func TestOneRouterOnTheOldInstanceHoldsTheRoute(t *testing.T) {
	notConverged(t, probeOf(t, 3, newRouter(t, served(2)), newRouter(t, served(1))).Serves(context.Background(), route), "the second router serves revision 1")
	notConverged(t, probeOf(t, 3, newRouter(t, served(1)), newRouter(t, served(2))).Serves(context.Background(), route), "the first router serves revision 1")
}

// Answers of the instance that are not in a row do not count: a router that alternates
// between two configurations has not converged.
func TestAnswersMustComeInARow(t *testing.T) {
	flapping := newRouter(t, served(2), served(1), served(2), served(1), served(2), served(1), served(2), served(1), served(2))
	p := probeOf(t, 3, flapping)
	p.Attempts = 9
	notConverged(t, p.Serves(context.Background(), route), "a router that alternates")
	// Two in a row after the old instance, then the third: that converges.
	settling := newRouter(t, served(1), served(2), served(2), served(2))
	if err := probeOf(t, 3, settling).Serves(context.Background(), route); err != nil {
		t.Fatalf("a router that settles on revision 2: %v", err)
	}
}

// An answer counts only when it carries the instance's revision, alone: no header, another
// revision or two values do not.
func TestOnlyTheInstancesOwnAnswerCounts(t *testing.T) {
	for what, a := range map[string]routerAnswer{
		"no header":               {status: http.StatusOK},
		"the old revision":        served(1),
		"a revision of no number": {status: http.StatusOK, revision: "2x"},
	} {
		t.Run(what, func(t *testing.T) {
			notConverged(t, probeOf(t, 1, newRouter(t, a)).Serves(context.Background(), route), what)
		})
	}
	// The probe proves the route, whatever the instance answers: the app's 404, a redirect, and
	// the 502 or 503 the router writes on the route that leads to the instance all carry its
	// revision. The instance's health is the certification's.
	for _, status := range []int{http.StatusNotFound, http.StatusFound, http.StatusBadGateway, http.StatusServiceUnavailable} {
		if err := probeOf(t, 2, newRouter(t, routerAnswer{status: status, revision: "2"})).Serves(context.Background(), route); err != nil {
			t.Fatalf("status %d from revision 2: %v", status, err)
		}
	}
}

// Two values of the header, as when the app wrote one and the router added its own instead of
// replacing it, do not count.
func TestTwoRevisionValuesDoNotCount(t *testing.T) {
	r := newRouter(t, served(2))
	r.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add(routes.RevisionHeader, "2")
		w.Header().Add(routes.RevisionHeader, "1")
	})
	notConverged(t, probeOf(t, 1, r).Serves(context.Background(), route), "two values")
}

// With no router pod to ask, nothing is proven.
func TestNoRouterToAskProvesNothing(t *testing.T) {
	notConverged(t, probeOf(t, 1).Serves(context.Background(), route), "no router pod")
	notConverged(t, probeOf(t, 1, nil).Serves(context.Background(), route), "a router pod with no address")
	// A pod with no address is left out; the others still answer.
	if err := probeOf(t, 1, nil, newRouter(t, served(2))).Serves(context.Background(), route); err != nil {
		t.Fatalf("one pod without an address and one serving revision 2: %v", err)
	}
}

// A router that cannot be reached is not converged, and the error says which pod.
func TestAnUnreachableRouterHoldsTheRoute(t *testing.T) {
	r := newRouter(t, served(2))
	p := probeOf(t, 1, r)
	r.srv.Close()
	err := p.Serves(context.Background(), route)
	notConverged(t, err, "an unreachable router")
	if !strings.Contains(err.Error(), "traefik/traefik-0") {
		t.Fatalf("the error %q does not name the pod", err)
	}
}

// A router pod the probe cannot reach, its port forward refused, holds the route: it may still
// lead to the old instance.
func TestARouterThePortForwardCannotReachHoldsTheRoute(t *testing.T) {
	p := probeOf(t, 1, newRouter(t, served(2)), newRouter(t, served(2)))
	reach := p.Forward
	p.Forward = func(ctx context.Context, pod corev1.Pod) (string, func(), error) {
		if pod.Name == "traefik-1" {
			return "", nil, errors.New("pods/portforward is forbidden")
		}
		return reach(ctx, pod)
	}
	notConverged(t, p.Serves(context.Background(), route), "traefik-1 cannot be reached")
}

// dyingForward is a port forward to target that carries one connection and then dies, as
// client-go's forward does when one of its connections fails: the local port is closed and
// every later dial to it is refused.
func dyingForward(t *testing.T, target string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		in, err := l.Accept()
		_ = l.Close()
		if err != nil {
			return
		}
		defer in.Close()
		out, err := net.Dial("tcp", target)
		if err != nil {
			return
		}
		defer out.Close()
		go func() { _, _ = io.Copy(out, in) }()
		_, _ = io.Copy(in, out)
	}()
	return l.Addr().String()
}

// A port forward that dies while a router is asked does not hold the route: the probe opens
// it again and keeps asking, within the same attempts (#1841).
func TestAPortForwardThatDiesIsOpenedAgain(t *testing.T) {
	r := newRouter(t, served(2))
	p := probeOf(t, 3, r)
	opened := 0
	p.Forward = func(_ context.Context, _ corev1.Pod) (string, func(), error) {
		opened++
		return dyingForward(t, r.srv.Listener.Addr().String()), func() {}, nil
	}
	if err := p.Serves(context.Background(), route); err != nil {
		t.Fatalf("the probe through a forward that dies after each connection: %v, want converged", err)
	}
	if opened < 2 {
		t.Fatalf("the forward was opened %d times, want it opened again once it died", opened)
	}
}
