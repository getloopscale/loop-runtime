// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package routes

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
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
// counts every request it holds open toward the app, a websocket for as long as it lives. Its
// admin listens on the pod's loopback only; the operator reads the count there through a port
// forward, without exec.
const (
	// SidecarName is the sidecar container's name.
	SidecarName = "inflight-proxy"
	// SidecarPortName is the name of the port the sidecar holds, the one the pod's Service
	// targets.
	SidecarPortName = "http"
	// SidecarAdminPort is the sidecar's admin port, on the pod's loopback.
	SidecarAdminPort = 9901
	// sidecarCluster is the sidecar's name for the app.
	sidecarCluster = "app"
	// inflightStat is the gauge of the requests the sidecar holds open toward the app.
	inflightStat = "cluster." + sidecarCluster + ".upstream_rq_active"
)

// Sidecar is the in-flight sidecar of a pod whose app listens on appPort, on the pod's loopback
// or on all addresses: it holds listen, named SidecarPortName, and proxies HTTP/1.1, h2c and
// websocket upgrades to the app with no timeout of its own, so a long request or a websocket
// lives as long as the app and the client keep it. image is Envoy, by digest.
func Sidecar(image string, listen, appPort int32) corev1.Container {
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
		Ports: []corev1.ContainerPort{{Name: SidecarPortName, ContainerPort: listen, Protocol: corev1.ProtocolTCP}},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(listen)}},
			PeriodSeconds: 2,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi"), corev1.ResourceCPU: resource.MustParse("10m")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             &yes,
			AllowPrivilegeEscalation: &no,
			ReadOnlyRootFilesystem:   &yes,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// sidecarConfig is the sidecar's Envoy bootstrap: one listener on listen that proxies to the app
// on 127.0.0.1:appPort, with no route timeout and no stream idle timeout, and the admin on the
// pod's loopback.
func sidecarConfig(listen, appPort int32) string {
	return fmt.Sprintf(`admin:
  address: {socket_address: {address: 127.0.0.1, port_value: %d}}
static_resources:
  listeners:
    - name: app
      address: {socket_address: {address: 0.0.0.0, port_value: %d}}
      filter_chains:
        - filters:
            - name: envoy.filters.network.http_connection_manager
              typed_config:
                "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
                stat_prefix: app
                codec_type: AUTO
                stream_idle_timeout: 0s
                upgrade_configs: [{upgrade_type: websocket}]
                route_config:
                  virtual_hosts:
                    - name: app
                      domains: ["*"]
                      routes:
                        - match: {prefix: "/"}
                          route: {cluster: %s, timeout: 0s}
                http_filters:
                  - name: envoy.filters.http.router
                    typed_config: {"@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router}
  clusters:
    - name: %s
      type: STATIC
      connect_timeout: 1s
      load_assignment:
        cluster_name: %s
        endpoints: [{lb_endpoints: [{endpoint: {address: {socket_address: {address: 127.0.0.1, port_value: %d}}}}]}]
`, SidecarAdminPort, listen, sidecarCluster, sidecarCluster, sidecarCluster, appPort)
}

// SidecarInFlight reads the requests in flight on a pod from its sidecar's admin, through a
// port forward to the pod's loopback.
func (r Routers) SidecarInFlight(ctx context.Context, pod corev1.Pod) (int64, error) {
	raw, err := r.forwardGet(ctx, pod, strconv.Itoa(SidecarAdminPort), "/stats?filter=^"+strings.ReplaceAll(inflightStat, ".", `\.`)+"$", 1<<16)
	if err != nil {
		return 0, err
	}
	return parseInFlight(raw)
}

// parseInFlight reads the gauge out of the admin's text stats ("<name>: <value>" lines).
func parseInFlight(raw []byte) (int64, error) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		name, value, ok := strings.Cut(sc.Text(), ": ")
		if !ok || name != inflightStat {
			continue
		}
		return strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	}
	return 0, fmt.Errorf("the sidecar reports no %s", inflightStat)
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
	pods, err := r.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(svc.Spec.Selector).String()})
	if err != nil {
		return fmt.Errorf("%w: the pods of Service %s/%s cannot be listed: %v", ErrRouted, namespace, root.Name, err)
	}
	read := r.InFlight
	if read == nil {
		read = r.SidecarInFlight
	}
	for _, pod := range pods.Items {
		// A pod that has ended or has no address serves nothing. A terminating one still does.
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed || pod.Status.PodIP == "" {
			continue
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
