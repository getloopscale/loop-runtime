// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// RevisionHeader is the response header that names the workload instance a route served a
// request from (celldelivery.RevisionHeader).
const RevisionHeader = celldelivery.RevisionHeader

// InstanceHeader is the header a preview route matches, naming the workload instance.
const InstanceHeader = cellapi.InstanceHeader

// ErrNotConverged is returned while a router of the cell does not serve the route from the
// instance it leads to yet, or while that cannot be told.
var ErrNotConverged = errors.New("the route does not serve the instance it leads to yet")

// Served is a route that must serve from one workload instance: every host of it, on every
// router, answering from the instance of Revision.
type Served struct {
	// Namespace is the environment's application namespace.
	Namespace string
	// Hosts are the hosts the route matches.
	Hosts []string
	// Revision is the revision the serving instance was created for, the value its responses
	// carry in RevisionHeader.
	Revision int64
	// Port is the routers' container port to ask; empty is the Prober's Port, the websecure
	// entry point. A candidate's preview route is asked on the preview entry point's port.
	Port string
	// Instance is the instance ID a preview route matches in cellapi.InstanceHeader; each
	// request carries it when it is not empty. A stable route matches the host alone, so its
	// requests carry none.
	Instance string
}

// Prober tells whether every router of the cell serves a route from the instance it leads to.
// It asks each router pod on its own, never the routers' Service: the Service spreads the
// requests over the pods, so any number of answers through it says nothing of a pod it did not
// pick, and that pod may still install the configuration that leads to the old instance.
type Prober struct {
	Kube kubernetes.Interface
	// Namespace and Selector select the router pods, as Routers does.
	Namespace string
	Selector  string
	// Config is the operator's client configuration, for the port forwards to the pods.
	Config *rest.Config
	// Port is the websecure entry point's container port on each router pod.
	Port string
	// Consecutive is how many answers in a row, per pod and per host, must come from the
	// instance.
	Consecutive int
	// Attempts bounds the requests of one call per pod and host; zero means 3 × Consecutive.
	Attempts int
	// RequestTimeout bounds each request; zero means DefaultProbeTimeout.
	RequestTimeout time.Duration
	// Forward opens a way to port of a pod and returns its address and how to close it; nil
	// forwards a local port through the API server with Config. The probe goes through a port
	// forward, as Routers reads a pod's configuration: the operator's namespace may deny its
	// egress to the router pods, and a forward is held to the pods/portforward grant instead.
	Forward func(ctx context.Context, pod corev1.Pod, port string) (address string, stop func(), err error)
}

// DefaultProbeTimeout bounds a request of the probe when Prober.RequestTimeout is zero.
const DefaultProbeTimeout = 5 * time.Second

// Serves returns nil once, on every router pod with an address and for every host of the
// route, Consecutive requests in a row are answered through the route that leads to the
// instance of route.Revision; an error that wraps ErrNotConverged otherwise. An answer counts
// when it carries RevisionHeader with the instance's revision, whatever its status: only the
// instance's own revision Middleware writes that value, so the router installed the route that
// leads there, and that is what the probe proves. A 502 or 503 Traefik wrote on that route
// counts too: whether the instance is healthy is the certification's question, not the
// route's. Any other answer, a header of another revision or none, and any error start the
// count again.
//
// The request carries the host as Host and as SNI, as a client's does. The certificate is not
// verified: the router may not have the route's certificate yet (a domain whose issuance is
// pending answers with Traefik's default one), and what the probe proves is the header, which
// only the route's Middleware writes.
func (p Prober) Serves(ctx context.Context, route Served) error {
	if p.Consecutive < 1 {
		return fmt.Errorf("routes: the probe needs at least one answer in a row, not %d", p.Consecutive)
	}
	if len(route.Hosts) == 0 {
		return fmt.Errorf("routes: a route of %s with no host cannot be probed", route.Namespace)
	}
	pods, err := p.Kube.CoreV1().Pods(p.Namespace).List(ctx, metav1.ListOptions{LabelSelector: p.Selector})
	if err != nil {
		return fmt.Errorf("%w: the router pods cannot be listed: %w", ErrNotConverged, err)
	}
	asked := 0
	for _, pod := range pods.Items {
		// A pod that ended or has no address serves nothing; one that starts loads the
		// configuration of when it starts.
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed || pod.Status.PodIP == "" {
			continue
		}
		if err := p.servesPod(ctx, pod, route); err != nil {
			return err
		}
		asked++
	}
	if asked == 0 {
		return fmt.Errorf("%w: no router pod matching %s in %s has an address to ask", ErrNotConverged, p.Selector, p.Namespace)
	}
	return nil
}

// servesPod asks one router pod about every host of the route, through one way to its port.
func (p Prober) servesPod(ctx context.Context, pod corev1.Pod, route Served) error {
	attempts, timeout := p.attempts(), p.timeout()
	// Every request to the pod, and the forward's setup, within this.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(len(route.Hosts)*attempts)*timeout+DefaultReadTimeout)
	defer cancel()
	port := route.Port
	if port == "" {
		port = p.Port
	}
	forward := p.Forward
	if forward == nil {
		forward = func(ctx context.Context, pod corev1.Pod, port string) (string, func(), error) {
			return forwardPort(ctx, p.Kube, p.Config, pod, port)
		}
	}
	way := &forwarded{open: func() (string, func(), error) { return forward(ctx, pod, port) }}
	if _, err := way.address(); err != nil {
		return fmt.Errorf("%w: router pod %s/%s cannot be reached: %w", ErrNotConverged, pod.Namespace, pod.Name, err)
	}
	defer way.close()
	for _, host := range route.Hosts {
		if err := p.servesOn(ctx, pod, way, host, route.Revision, route.Instance); err != nil {
			return err
		}
	}
	return nil
}

// forwarded is the way to one router pod's port. client-go ends a whole port forward when one
// of its connections fails, and its local port then refuses every dial: a request that fails
// drops the forward, and the next one opens another (#1841).
type forwarded struct {
	open  func() (string, func(), error)
	local string
	stop  func()
}

// address returns the local address of the forward, opening it if none is open.
func (f *forwarded) address() (string, error) {
	if f.stop != nil {
		return f.local, nil
	}
	local, stop, err := f.open()
	if err != nil {
		return "", err
	}
	f.local, f.stop = local, stop
	return local, nil
}

// close ends the forward, if one is open.
func (f *forwarded) close() {
	if f.stop != nil {
		f.stop()
		f.stop = nil
	}
}

func (p Prober) attempts() int {
	if p.Attempts == 0 {
		return 3 * p.Consecutive
	}
	return p.Attempts
}

func (p Prober) timeout() time.Duration {
	if p.RequestTimeout == 0 {
		return DefaultProbeTimeout
	}
	return p.RequestTimeout
}

// servesOn asks one router pod, through way, about one host until Consecutive answers in a row
// come from the instance of revision, or the attempts run out.
func (p Prober) servesOn(ctx context.Context, pod corev1.Pod, way *forwarded, host string, revision int64, instance string) error {
	attempts, timeout := p.attempts(), p.timeout()
	transport := &http.Transport{
		// The pod, whatever the host resolves to.
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			address, err := way.address()
			if err != nil {
				return nil, err
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err == nil || ctx.Err() != nil {
				return conn, err
			}
			// A forward that died refuses the dial: one more forward, for this request.
			way.close()
			if address, err = way.address(); err != nil {
				return nil, err
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
		TLSClientConfig: &tls.Config{ServerName: host, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // the header is the proof, see Serves
		// One connection per request: a kept connection would pin the answers to the
		// configuration Traefik had when it opened.
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	want := strconv.FormatInt(revision, 10)
	run, last := 0, ""
	for i := 0; i < attempts && run < p.Consecutive; i++ {
		got, err := p.ask(ctx, client, host, instance)
		switch {
		case err != nil:
			// The forward may have died with the request: the next one opens another.
			way.close()
			run, last = 0, err.Error()
		case !slices.Equal(got.revision, []string{want}):
			run, last = 0, fmt.Sprintf("%s %q", RevisionHeader, got.revision)
		default:
			run++
		}
	}
	if run < p.Consecutive {
		return fmt.Errorf("%w: router pod %s/%s answered host %s%s with %d in a row from revision %d of the %d needed in %d attempts (last: %s)",
			ErrNotConverged, pod.Namespace, pod.Name, host, forInstance(instance), run, revision, p.Consecutive, attempts, last)
	}
	return nil
}

// forInstance names the instance a request asked for in an error, if it asked for one.
func forInstance(instance string) string {
	if instance == "" {
		return ""
	}
	return " for instance " + instance
}

type answer struct {
	status   int
	revision []string
}

func (p Prober) ask(ctx context.Context, client *http.Client, host, instance string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return answer{}, err
	}
	if instance != "" {
		req.Header.Set(InstanceHeader, instance)
	}
	resp, err := client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return answer{status: resp.StatusCode, revision: resp.Header.Values(RevisionHeader)}, nil
}
