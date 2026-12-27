// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package routes tells whether the routers of a cell still route to a root Service.
//
// Every router replica (a Traefik pod) installs the configuration on its own, so a Service the
// desired routes no longer name may still be installed on a replica whose provider lags. A root
// is drained of routes only when no desired route names it and every replica has installed the
// desired routes and nothing built from the root.
package routes

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	httpstreamspdy "k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// ErrRouted: a desired route or a router replica still routes to the root, or that cannot be
// told now.
var ErrRouted = errors.New("the root is still routed")

// Routers reads the routes of a cell and the runtime configuration of its router replicas.
type Routers struct {
	Kube    kubernetes.Interface
	Dynamic dynamic.Interface
	// Config is the operator's client configuration, for the port forwards to the replicas.
	Config *rest.Config
	// Namespace and Selector select the router pods.
	Namespace string
	Selector  string
	// Port is the port of each router pod where its API listens, on the pod's loopback only
	// (infra/helm/traefik/values.yaml).
	Port string
	// ReadTimeout bounds each read of a replica (Rawdata), the port forward included; zero
	// means DefaultReadTimeout.
	ReadTimeout time.Duration
	// InFlight reads the requests in flight on a pod of a root, from its sidecar; nil reads
	// SidecarInFlight.
	InFlight func(ctx context.Context, pod corev1.Pod) (int64, error)
	// Pods is the client that reads the sidecars, over the pod network; nil is a client
	// whose reads end after SidecarReadTimeout.
	Pods *http.Client
	// Fetch reads the runtime configuration of a router pod; nil reads Rawdata.
	Fetch func(ctx context.Context, pod corev1.Pod) ([]byte, error)
}

func gvr(resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: Group, Version: "v1alpha1", Resource: resource}
}

// Drained returns nil when nothing routes to root, a root of the roots' namespace, and an
// error that wraps ErrRouted otherwise. A root that is not a core Service is never routed.
//
// The proof is, in this order:
//   - No IngressRoute, TraefikService or Middleware of any namespace names the root: the
//     cell's Traefik follows references across namespaces.
//   - At least one router pod answers, and every router pod with an address answers its
//     runtime configuration, ready or not, terminating or not.
//   - Each of them builds no service from the root, and builds services from exactly the
//     Services of the namespace that the routes lead to: it has loaded the routes, so its
//     provider does not lag behind a change that dropped the root.
//   - No pod the root's Service selects has a request in flight, as its sidecar counts them
//     (Sidecar): a request the routers sent before they dropped the root, a websocket among
//     them, ends before the root and its pods go.
//
// A replica tells which Kubernetes Service it built a service from in the service's metadata,
// whatever Traefik named the service. Every read error, and a replica that builds a service of
// a Kubernetes provider without that metadata, fails closed.
func (r Routers) Drained(ctx context.Context, namespace string, root roots.Root) error {
	if root.Group != "" || root.Resource != "services" {
		return nil
	}
	desired, err := r.desired(ctx, namespace, root.Name)
	if err != nil {
		return err
	}
	pods, err := r.Kube.CoreV1().Pods(r.Namespace).List(ctx, metav1.ListOptions{LabelSelector: r.Selector})
	if err != nil {
		return fmt.Errorf("%w: the router pods cannot be listed: %v", ErrRouted, err)
	}
	read := 0
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		// A pod without an address serves nothing yet; it loads the configuration of when it
		// starts, which no longer names the root.
		if pod.Status.PodIP == "" {
			continue
		}
		if err := r.replicaDrained(ctx, pod, namespace, root.Name, desired); err != nil {
			return err
		}
		read++
	}
	if read == 0 {
		return fmt.Errorf("%w: no router pod matching %s in %s has an address to read", ErrRouted, r.Selector, r.Namespace)
	}
	// No router sends the root a new request any more: what is left is in flight.
	return r.idle(ctx, namespace, root)
}

// desired returns the Services of namespace that the cell's routing objects lead to, or an
// error wrapping ErrRouted when a routing object names the root. Traefik builds every routing
// object, a TraefikService no route leads to included (pkg/provider/kubernetes/crd/kubernetes.go
// in v3.8.2), so the Services each one names are installed, whatever leads to it.
func (r Routers) desired(ctx context.Context, namespace, root string) (map[string]bool, error) {
	leads := map[string]bool{}
	for _, resource := range []string{resourceIngressRoutes, resourceTraefikServices, resourceMiddlewares} {
		list, err := r.Dynamic.Resource(gvr(resource)).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("%w: the %s cannot be listed: %v", ErrRouted, resource, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			refs, err := references(resource, obj)
			if err != nil {
				return nil, fmt.Errorf("%w: %s %s/%s cannot be read: %v", ErrRouted, resource, obj.GetNamespace(), obj.GetName(), err)
			}
			for _, ref := range refs {
				if names(ref, namespace, root) {
					return nil, fmt.Errorf("%w: %s %s/%s routes to %s", ErrRouted, obj.GetKind(), obj.GetNamespace(), obj.GetName(), root)
				}
				if ref.Provider == "" && !ref.traefikService && ref.Namespace == namespace {
					leads[ref.Name] = true
				}
			}
		}
	}
	return leads, nil
}

// names reports whether a reference may name root, a Service of namespace. A reference by name
// to a service of the Kubernetes providers (namespace-name-port@kubernetescrd) is taken to
// name it when its name starts with the namespace and the root's name.
func names(ref reference, namespace, root string) bool {
	if ref.traefikService {
		return false
	}
	switch ref.Provider {
	case "":
		return ref.Namespace == namespace && ref.Name == root
	case "kubernetescrd", "kubernetes":
		prefix := normalize(namespace + "-" + root)
		return ref.Name == prefix || strings.HasPrefix(ref.Name, prefix+"-")
	default:
		return false
	}
}

// configuration is the part of Traefik's /api/rawdata the reader needs: the services of every
// protocol, with the Kubernetes objects each was built from.
type configuration struct {
	Services    map[string]builtService `json:"services"`
	TCPServices map[string]builtService `json:"tcpServices"`
	UDPServices map[string]builtService `json:"udpServices"`
}

type builtService struct {
	Status       string          `json:"status"`
	LoadBalancer json.RawMessage `json:"loadBalancer"`
	Metadata     *struct {
		Kubernetes *struct {
			Sources []struct {
				Group     string `json:"group"`
				Kind      string `json:"kind"`
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"sources"`
		} `json:"kubernetes"`
	} `json:"metadata"`
}

// replicaDrained reads one router pod's runtime configuration: it builds no service from
// root, and builds services from exactly the desired Services of namespace.
func (r Routers) replicaDrained(ctx context.Context, pod corev1.Pod, namespace, root string, desired map[string]bool) error {
	fetch := r.Fetch
	if fetch == nil {
		fetch = r.Rawdata
	}
	raw, err := fetch(ctx, pod)
	if err != nil {
		return fmt.Errorf("%w: router pod %s/%s did not answer: %v", ErrRouted, pod.Namespace, pod.Name, err)
	}
	var c configuration
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("%w: router pod %s/%s answered an unreadable configuration: %v", ErrRouted, pod.Namespace, pod.Name, err)
	}
	// present: the Services of namespace the replica built a service from, whatever its
	// status; serving: those of a service that is not disabled.
	present, serving := map[string]string{}, map[string]bool{}
	for _, services := range []map[string]builtService{c.Services, c.TCPServices, c.UDPServices} {
		for key, svc := range services {
			if svc.Metadata == nil || svc.Metadata.Kubernetes == nil || len(svc.Metadata.Kubernetes.Sources) == 0 {
				// A Kubernetes provider builds a balancer of servers from a Service and says
				// which; one that does not cannot be told apart from the root's.
				if len(svc.LoadBalancer) > 0 && kubernetesProvider(key) {
					return fmt.Errorf("%w: router pod %s/%s does not say which Service it built service %s from", ErrRouted, pod.Namespace, pod.Name, key)
				}
				continue
			}
			for _, src := range svc.Metadata.Kubernetes.Sources {
				if src.Group != "" || src.Kind != "Service" || src.Namespace != namespace {
					continue
				}
				present[src.Name] = key
				if svc.Status != "disabled" {
					serving[src.Name] = true
				}
			}
		}
	}
	for name := range desired {
		if !serving[name] {
			return fmt.Errorf("%w: router pod %s/%s has not installed the routes to Service %s/%s", ErrRouted, pod.Namespace, pod.Name, namespace, name)
		}
	}
	// The root is never desired: a routing object that names it is refused before.
	for name, key := range present {
		if desired[name] {
			continue
		}
		if name == root {
			return fmt.Errorf("%w: router pod %s/%s installs %s (service %s)", ErrRouted, pod.Namespace, pod.Name, root, key)
		}
		return fmt.Errorf("%w: router pod %s/%s still installs Service %s/%s, which no route leads to: its routes lag", ErrRouted, pod.Namespace, pod.Name, namespace, name)
	}
	return nil
}

func kubernetesProvider(key string) bool {
	return strings.HasSuffix(key, "@kubernetescrd") || strings.HasSuffix(key, "@kubernetes")
}

// Rawdata reads a router pod's runtime configuration (/api/rawdata) through a port forward to
// its API port, which listens on the pod's loopback only.
func (r Routers) Rawdata(ctx context.Context, pod corev1.Pod) ([]byte, error) {
	if r.Config == nil {
		return nil, errors.New("routes: no client configuration to forward a port with")
	}
	timeout := r.ReadTimeout
	if timeout <= 0 {
		timeout = DefaultReadTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	local, stop, err := forwardPort(ctx, r.Kube, r.Config, pod, r.Port)
	if err != nil {
		return nil, err
	}
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s/api/rawdata", local), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("/api/rawdata answered %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// forwardPort forwards a local port to port of pod through the API server, until stop is called
// or ctx ends, and returns the local address. A port forward reaches the pod's loopback and is
// held to the RBAC of pods/portforward, not to the network policies of the operator's namespace.
func forwardPort(ctx context.Context, kube kubernetes.Interface, config *rest.Config, pod corev1.Pod, port string) (string, func(), error) {
	if config == nil {
		return "", nil, errors.New("routes: no client configuration to forward a port with")
	}
	transport, upgrader, err := forwardTransport(ctx, config)
	if err != nil {
		return "", nil, err
	}
	url := kube.CoreV1().RESTClient().Post().Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("portforward").URL()
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, url)
	stopCh, ready := make(chan struct{}), make(chan struct{})
	stop := sync.OnceFunc(func() { close(stopCh) })
	forward, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{"0:" + port}, stopCh, ready, io.Discard, io.Discard)
	if err != nil {
		return "", nil, err
	}
	failed := make(chan error, 1)
	go func() { failed <- forward.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-failed:
		stop()
		return "", nil, fmt.Errorf("port forward to %s/%s: %w", pod.Namespace, pod.Name, err)
	case <-ctx.Done():
		stop()
		return "", nil, ctx.Err()
	}
	ports, err := forward.GetPorts()
	if err != nil || len(ports) != 1 {
		stop()
		return "", nil, fmt.Errorf("port forward to %s/%s: no local port (%w)", pod.Namespace, pod.Name, err)
	}
	return fmt.Sprintf("127.0.0.1:%d", ports[0].Local), stop, nil
}

// DefaultReadTimeout bounds a read of a replica when Routers.ReadTimeout is zero.
const DefaultReadTimeout = 30 * time.Second

// forwardTransport is spdy.RoundTripperFor(config) with every connection it opens closed when
// ctx ends. client-go neither sends the upgrade request with a context nor sets a deadline on
// reading its answer, so an API server that accepts the request and never answers would hold
// the read, and its connection, for good. The connections go straight to the API server, with
// no proxy: the operator runs in the cluster.
func forwardTransport(ctx context.Context, config *rest.Config) (http.RoundTripper, spdy.Upgrader, error) {
	tlsConfig, err := rest.TLSConfigFor(config)
	if err != nil {
		return nil, nil, err
	}
	if tlsConfig == nil {
		// With no TLS configuration of its own, the SPDY dialer would skip verification of
		// an https server; verify it against the system roots instead.
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	dial := func(_ context.Context, network, address string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		return conn, nil
	}
	upgrader, err := httpstreamspdy.NewRoundTripperWithConfig(httpstreamspdy.RoundTripperConfig{
		PingPeriod:       5 * time.Second,
		UpgradeTransport: &http.Transport{TLSClientConfig: tlsConfig, DialContext: dial},
	})
	if err != nil {
		return nil, nil, err
	}
	transport, err := rest.HTTPWrappersForConfig(config, upgrader)
	if err != nil {
		return nil, nil, err
	}
	return transport, upgrader, nil
}

// normalize is Traefik's provider.Normalize: every run of characters that are neither letters
// nor digits becomes one dash.
func normalize(name string) string {
	return strings.Join(strings.FieldsFunc(name, func(c rune) bool {
		return !unicode.IsLetter(c) && !unicode.IsNumber(c)
	}), "-")
}
