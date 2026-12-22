// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/getloopscale/loop-runtime/operators/internal/roots"
)

// The in-flight sidecar. Traefik exposes no count of the requests in flight to a Service, so each
// pod a route reaches runs an Envoy in front of the app (a native sidecar: an init container
// that restarts always, started before the app and stopped after it). The pod's Service routes
// to the sidecar's named port, the sidecar proxies to the app on the pod's loopback, and it
// counts every request it holds open, a websocket for as long as it lives. The operator reads
// that count over the pod network, from a stats port that answers one GET and nothing else; the
// admin itself listens on the pod's loopback only. No port forward and no exec are involved.
const (
	// SidecarName is the sidecar container's name.
	SidecarName = "inflight-proxy"
	// SidecarPortName is the name of the port the sidecar holds, the one the pod's Service
	// targets.
	SidecarPortName = "http"
	// SidecarStatsPortName is the name of the sidecar's stats port, which the operator reads.
	SidecarStatsPortName = "inflight-stats"
	// SidecarStatsPort is the sidecar's stats port, on the pod's address.
	SidecarStatsPort = 9090
	// SidecarStatsPath is the one path the stats port answers, to GET only.
	SidecarStatsPath = "/stats/prometheus"
	// SidecarReadTimeout bounds a read of a sidecar's stats.
	SidecarReadTimeout = 5 * time.Second
	// sidecarAdminPort is the sidecar's admin port, on the pod's loopback.
	sidecarAdminPort = 9901
	// sidecarPrefix is the stat prefix of the sidecar's connection manager toward the app.
	sidecarPrefix = "app"
	// inflightStat is the gauge of the requests the sidecar holds open, from the moment it reads
	// their headers to their end, whether or not they reached the app yet.
	inflightStat = "http." + sidecarPrefix + ".downstream_rq_active"
	// inflightSample is the gauge's sample in the Prometheus exposition.
	inflightSample = `envoy_http_downstream_rq_active{envoy_http_conn_manager_prefix="` + sidecarPrefix + `"}`
	// SidecarStatsPolicyName is the name of the NetworkPolicy that lets the operator read the
	// sidecars of a namespace (SidecarStatsPolicy).
	SidecarStatsPolicyName = "loop-runtime-inflight-stats"
)

// NewSidecar is the in-flight sidecar of a pod whose app listens on appPort, on the pod's
// loopback or on all addresses: it holds listen, named SidecarPortName, and proxies HTTP/1.1,
// h2c (as HTTP/2 to the app) and websocket upgrades to the app with no timeout of its own, so a
// long request or a websocket lives as long as the app and the client keep it. image is Envoy,
// by digest. The sidecar also holds SidecarStatsPort and its admin port, so neither listen nor
// appPort may be one of them, and they may not be the same port.
func NewSidecar(image string, listen, appPort int32) (corev1.Container, error) {
	for _, held := range []int32{SidecarStatsPort, sidecarAdminPort} {
		if listen == held || appPort == held {
			return corev1.Container{}, fmt.Errorf("routes: port %d is the in-flight sidecar's own, so neither the sidecar's listen port nor the app's may be it", held)
		}
	}
	if listen == appPort {
		return corev1.Container{}, fmt.Errorf("routes: the in-flight sidecar and the app cannot both listen on %d", listen)
	}
	always := corev1.ContainerRestartPolicyAlways
	no, yes := false, true
	return corev1.Container{
		Name:          SidecarName,
		Image:         image,
		RestartPolicy: &always,
		Args: []string{
			"--config-yaml", sidecarConfig(listen, appPort),
			"--concurrency", "2",
			"--disable-hot-restart",
			"--log-level", "warning",
		},
		Ports: []corev1.ContainerPort{
			{Name: SidecarPortName, ContainerPort: listen, Protocol: corev1.ProtocolTCP},
			{Name: SidecarStatsPortName, ContainerPort: SidecarStatsPort, Protocol: corev1.ProtocolTCP},
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(listen)}},
			PeriodSeconds: 2,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi"), corev1.ResourceCPU: resource.MustParse("10m")},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory:           resource.MustParse("128Mi"),
				corev1.ResourceCPU:              resource.MustParse("200m"),
				corev1.ResourceEphemeralStorage: resource.MustParse("64Mi"),
			},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             &yes,
			AllowPrivilegeEscalation: &no,
			ReadOnlyRootFilesystem:   &yes,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}, nil
}

// sidecarConfig is the sidecar's Envoy bootstrap. The listener on listen proxies to the app on
// 127.0.0.1:appPort in the protocol the client spoke, with no route timeout and no stream idle
// timeout. The listener on SidecarStatsPort passes a GET of SidecarStatsPath to the admin, on
// the pod's loopback, and answers 404 to everything else, so the admin's other endpoints are
// out of reach from the pod network.
func sidecarConfig(listen, appPort int32) string {
	return fmt.Sprintf(`admin:
  address: {socket_address: {address: 127.0.0.1, port_value: %[1]d}}
static_resources:
  listeners:
    - name: app
      address: {socket_address: {address: 0.0.0.0, port_value: %[2]d}}
      filter_chains:
        - filters:
            - name: envoy.filters.network.http_connection_manager
              typed_config:
                "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
                stat_prefix: %[3]s
                codec_type: AUTO
                stream_idle_timeout: 0s
                upgrade_configs: [{upgrade_type: websocket}]
                route_config:
                  virtual_hosts:
                    - name: app
                      domains: ["*"]
                      routes:
                        - match: {prefix: "/"}
                          route: {cluster: app, timeout: 0s}
                http_filters:
                  - name: envoy.filters.http.router
                    typed_config: {"@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router}
    - name: stats
      address: {socket_address: {address: 0.0.0.0, port_value: %[4]d}}
      filter_chains:
        - filters:
            - name: envoy.filters.network.http_connection_manager
              typed_config:
                "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
                stat_prefix: stats
                codec_type: HTTP1
                route_config:
                  virtual_hosts:
                    - name: stats
                      domains: ["*"]
                      routes:
                        - match:
                            path: %[5]s
                            headers: [{name: ":method", string_match: {exact: GET}}]
                          route: {cluster: admin, timeout: 5s}
                        - match: {prefix: "/"}
                          direct_response: {status: 404}
                http_filters:
                  - name: envoy.filters.http.router
                    typed_config: {"@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router}
  clusters:
    - name: app
      type: STATIC
      connect_timeout: 1s
      typed_extension_protocol_options:
        envoy.extensions.upstreams.http.v3.HttpProtocolOptions:
          "@type": type.googleapis.com/envoy.extensions.upstreams.http.v3.HttpProtocolOptions
          use_downstream_protocol_config: {http_protocol_options: {}, http2_protocol_options: {}}
      load_assignment:
        cluster_name: app
        endpoints: [{lb_endpoints: [{endpoint: {address: {socket_address: {address: 127.0.0.1, port_value: %[6]d}}}}]}]
    - name: admin
      type: STATIC
      connect_timeout: 1s
      load_assignment:
        cluster_name: admin
        endpoints: [{lb_endpoints: [{endpoint: {address: {socket_address: {address: 127.0.0.1, port_value: %[1]d}}}}]}]
`, sidecarAdminPort, listen, sidecarPrefix, SidecarStatsPort, SidecarStatsPath, appPort)
}

// SidecarStatsPolicy lets the pods labelled readerPods in readerNamespace, the operator's, read
// the stats port of every pod in namespace, and adds nothing else. It is an allow on top of the
// namespace's deny-all ingress policy (tenantpolicy), which every delivery namespace has.
func SidecarStatsPolicy(namespace, readerNamespace string, readerPods map[string]string) (*networkingv1.NetworkPolicy, error) {
	if len(readerPods) == 0 {
		return nil, errors.New("routes: the stats policy needs the operator's pod labels: without them it admits every pod of its namespace")
	}
	tcp := corev1.ProtocolTCP
	port := intstr.FromInt32(SidecarStatsPort)
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SidecarStatsPolicyName},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: readerNamespace}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: readerPods},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
			}},
		},
	}, nil
}

// SidecarInFlight reads the requests in flight on a pod from its sidecar's stats port, at the
// pod's address, within SidecarReadTimeout.
func (r Routers) SidecarInFlight(ctx context.Context, pod corev1.Pod) (int64, error) {
	port, ok := statsPort(pod)
	if !ok {
		return 0, fmt.Errorf("it runs no %s sidecar with a port named %s", SidecarName, SidecarStatsPortName)
	}
	if pod.Status.PodIP == "" {
		return 0, errors.New("it has no address")
	}
	ctx, cancel := context.WithTimeout(ctx, SidecarReadTimeout)
	defer cancel()
	query := url.Values{"filter": {"^" + strings.ReplaceAll(inflightStat, ".", `\.`) + "$"}}
	target := "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(int(port))) + SidecarStatsPath + "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	c := http.Client{Timeout: SidecarReadTimeout}
	if r.Pods != nil {
		c = *r.Pods
	}
	// The count must be the pod's own: a redirect is an answer, and not a 200.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("%s answered %s", SidecarStatsPath, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return 0, err
	}
	return parseInFlight(raw)
}

// statsPort is the port named SidecarStatsPortName of the pod's in-flight sidecar.
func statsPort(pod corev1.Pod) (int32, bool) {
	for _, c := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
		if c.Name != SidecarName {
			continue
		}
		for _, p := range c.Ports {
			if p.Name == SidecarStatsPortName {
				return p.ContainerPort, true
			}
		}
	}
	return 0, false
}

// parseInFlight reads the gauge out of the Prometheus exposition: the sample of the app's
// connection manager, and no other.
func parseInFlight(raw []byte) (int64, error) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		sample, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if !ok || sample != inflightSample {
			continue
		}
		return strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	}
	return 0, fmt.Errorf("the sidecar reports no %s", inflightSample)
}

// idle returns nil when no pod root's Service selects has a request in flight, and an error
// that wraps ErrRouted otherwise or when that cannot be told.
func (r Routers) idle(ctx context.Context, namespace string, root roots.Root) error {
	svc, err := r.Kube.CoreV1().Services(namespace).Get(ctx, root.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err) && root.UID == "":
		// Never created: it served nothing.
		return nil
	case err != nil:
		return fmt.Errorf("%w: Service %s/%s cannot be read: %v", ErrRouted, namespace, root.Name, err)
	case root.UID != "" && svc.UID != root.UID:
		return fmt.Errorf("%w: Service %s/%s is not the root (UID %s, the root's is %s)", ErrRouted, namespace, root.Name, svc.UID, root.UID)
	case len(svc.Spec.Selector) == 0:
		return fmt.Errorf("%w: Service %s/%s selects no pods, so what is in flight to it cannot be read", ErrRouted, namespace, root.Name)
	}
	// What reaches the app past the sidecar is not counted: every port of the Service goes
	// through the sidecar's named port.
	for _, p := range svc.Spec.Ports {
		if p.TargetPort.Type != intstr.String || p.TargetPort.StrVal != SidecarPortName {
			return fmt.Errorf("%w: port %s of Service %s/%s does not target the sidecar (it targets %s), so what is in flight to it cannot be read", ErrRouted, p.Name, namespace, root.Name, p.TargetPort.String())
		}
	}
	pods, err := r.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(svc.Spec.Selector).String()})
	if err != nil {
		return fmt.Errorf("%w: the pods of Service %s/%s cannot be listed: %v", ErrRouted, namespace, root.Name, err)
	}
	read := r.InFlight
	if read == nil {
		read = r.SidecarInFlight
	}
	for _, pod := range pods.Items {
		// A pod that has ended serves nothing. A terminating one still does, and one without an
		// address is read and fails: what it serves cannot be told.
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		if !sidecarHoldsPort(pod) {
			return fmt.Errorf("%w: pod %s/%s does not route port %s through the sidecar, so what is in flight on it cannot be read", ErrRouted, pod.Namespace, pod.Name, SidecarPortName)
		}
		if pod.Status.PodIP == "" {
			return fmt.Errorf("%w: pod %s/%s has no address, so what is in flight on it cannot be read", ErrRouted, pod.Namespace, pod.Name)
		}
		n, err := read(ctx, pod)
		if err != nil {
			return fmt.Errorf("%w: pod %s/%s did not report its requests in flight: %v", ErrRouted, pod.Namespace, pod.Name, err)
		}
		if n != 0 {
			return fmt.Errorf("%w: pod %s/%s has %d requests in flight", ErrRouted, pod.Namespace, pod.Name, n)
		}
	}
	return nil
}

// sidecarHoldsPort tells whether the pod's port named SidecarPortName, the one the root's
// Service targets, is the in-flight sidecar's and no other container's.
func sidecarHoldsPort(pod corev1.Pod) bool {
	holders, sidecar := 0, false
	for _, c := range append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...) {
		for _, p := range c.Ports {
			if p.Name == SidecarPortName {
				holders++
				sidecar = sidecar || (c.Name == SidecarName && listensOn(c, p.ContainerPort))
			}
		}
	}
	return holders == 1 && sidecar
}

// listensOn tells whether the sidecar's proxy listener, the one in front of the app, is on port.
func listensOn(c corev1.Container, port int32) bool {
	listener := fmt.Sprintf("- name: app\n      address: {socket_address: {address: 0.0.0.0, port_value: %d}}\n", port)
	for i, arg := range c.Args {
		if arg == "--config-yaml" && i+1 < len(c.Args) {
			return strings.Contains(c.Args[i+1], listener)
		}
	}
	return false
}
