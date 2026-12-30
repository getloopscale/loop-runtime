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
	// instances is the instance header of each request, "" for none.
	instances []string
	srv       *httptest.Server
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
		r.instances = append(r.instances, strings.Join(req.Header.Values(routes.InstanceHeader), ","))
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
		Forward: func(_ context.Context, pod corev1.Pod, _ string) (string, func(), error) {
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
	p.Forward = func(ctx context.Context, pod corev1.Pod, port string) (string, func(), error) {
		if pod.Name == "traefik-1" {
			return "", nil, errors.New("pods/portforward is forbidden")
		}
		return reach(ctx, pod, port)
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
	p.Forward = func(_ context.Context, _ corev1.Pod, _ string) (string, func(), error) {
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

// portsAsked wraps p's forward to record the port each forward was opened to.
func portsAsked(p *routes.Prober) *[]string {
	var mu sync.Mutex
	ports := &[]string{}
	forward := p.Forward
	p.Forward = func(ctx context.Context, pod corev1.Pod, port string) (string, func(), error) {
		mu.Lock()
		*ports = append(*ports, port)
		mu.Unlock()
		return forward(ctx, pod, port)
	}
	return ports
}

// A candidate's preview route is asked on the port its Served names, and every request carries
// the candidate's instance in the instance header, which is what its twin matches (#1967).
func TestACandidateIsAskedOnItsPortWithItsInstanceHeader(t *testing.T) {
	a, b := newRouter(t, served(2)), newRouter(t, served(2))
	p := probeOf(t, 2, a, b)
	ports := portsAsked(&p)
	candidate := route
	candidate.Port, candidate.Instance = "9002", "0a1b2c3d"
	if err := p.Serves(context.Background(), candidate); err != nil {
		t.Fatalf("a candidate every router serves through its twin: %v, want converged", err)
	}
	for _, port := range *ports {
		if port != "9002" {
			t.Fatalf("forwards opened to ports %v, want 9002 alone", *ports)
		}
	}
	for _, r := range []*router{a, b} {
		if len(r.instances) == 0 {
			t.Fatal("a router was not asked")
		}
		for _, got := range r.instances {
			if got != "0a1b2c3d" {
				t.Fatalf("requests carried instance headers %q, want 0a1b2c3d on each", r.instances)
			}
		}
	}
}

// A stable route is asked on the Prober's port with no instance header: it matches the host
// alone, and a header would name an instance the route does not choose.
func TestAStableRouteIsAskedWithNoInstanceHeader(t *testing.T) {
	r := newRouter(t, served(2))
	p := probeOf(t, 2, r)
	ports := portsAsked(&p)
	if err := p.Serves(context.Background(), route); err != nil {
		t.Fatalf("a stable route the router serves: %v, want converged", err)
	}
	if len(*ports) == 0 || (*ports)[0] != "8443" {
		t.Fatalf("forwards opened to ports %v, want 8443", *ports)
	}
	for _, got := range r.instances {
		if got != "" {
			t.Fatalf("requests carried instance headers %q, want none", r.instances)
		}
	}
}

// A candidate that a router does not serve fails the probe with the instance it asked for, so
// the component's message tells a twin not yet loaded from a stable route that lags.
func TestACandidateNotServedNamesItsInstance(t *testing.T) {
	p := probeOf(t, 1, newRouter(t, served(1)))
	candidate := route
	candidate.Port, candidate.Instance = "9002", "0a1b2c3d"
	err := p.Serves(context.Background(), candidate)
	notConverged(t, err, "the router answers from revision 1")
	if !strings.Contains(err.Error(), "for instance 0a1b2c3d") {
		t.Fatalf("the probe answered %v, want it to name instance 0a1b2c3d", err)
	}
}
