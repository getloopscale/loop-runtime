// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build eks

package ekstest

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

const (
	// sidecarListen and appListen are the ports of the app pod: the sidecar holds sidecarListen
	// and the app listens on the pod's loopback at appListen.
	sidecarListen, appListen = 8080, 8081
	// heldFor is how long the client's request stays open; appDrain is how long the app lets the
	// requests in flight end after SIGTERM, longer than what is left of the held request.
	heldFor, appDrain = 40 * time.Second, 60 * time.Second
)

// The probe outcomes are the proof backend's exit codes.
const (
	answered  = 0
	unreached = 2
)

// operatorLabels are the cell operator's pod labels, the ones the stats policy admits.
var operatorLabels = map[string]string{"app.kubernetes.io/name": "loop-runtime-delivery-operator"}

// On the EKS version preprod runs, the in-flight sidecar the operator renders (routes.NewSidecar)
// runs as a native sidecar: an init container with restartPolicy Always that the kubelet starts
// before the app and stops after it. While the app drains a request after SIGTERM, the sidecar
// still carries it and still counts it, and the operator reads that count from a pod with its
// labels over the pod network, through the VPC CNI's NetworkPolicy, without exec. Nothing else
// reads the stats port, and the operator reads nothing else of the pod.
func TestEnvoySidecarStartsFirstAndStopsLast(t *testing.T) {
	ev := record(t, "native-sidecar")
	ctx := context.Background()
	envoy, backend := pinnedImageEnv(t, "EKS_ENVOY_IMAGE"), pinnedImageEnv(t, "EKS_BACKEND_IMAGE")

	ev.check("cluster is EKS 1.37", regexp.MustCompile(`^v1\.37\.\d+-eks-`).MatchString(cellInfo.ServerVersion), cellInfo)

	app, readers, others, clients := namespace(t, "sidecar"), namespace(t, "stats-reader"), namespace(t, "stats-other"), namespace(t, "sidecar-client")
	statsPolicy, err := routes.SidecarStatsPolicy(app, readers, operatorLabels)
	if err != nil {
		t.Fatal(err)
	}
	tcp := corev1.ProtocolTCP
	appPort := intstr.FromInt32(sidecarListen)
	policies := []*networkingv1.NetworkPolicy{
		// Every delivery namespace denies all ingress (tenantpolicy).
		{
			ObjectMeta: metav1.ObjectMeta{Name: "deny-all"},
			Spec:       networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}},
		},
		statsPolicy,
		// The proof's client stands where Traefik stands in a cell: let in to the sidecar's port.
		{
			ObjectMeta: metav1.ObjectMeta{Name: "client-to-sidecar"},
			Spec: networkingv1.NetworkPolicySpec{
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					From:  []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: clients}}}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &appPort}},
				}},
			},
		},
	}
	for _, np := range policies {
		np.Namespace = app
		if _, err := cell.NetworkingV1().NetworkPolicies(app).Create(ctx, np, metav1.CreateOptions{}); err != nil {
			t.Fatalf("NetworkPolicy %s: %v", np.Name, err)
		}
	}

	sidecar, err := routes.NewSidecar(envoy, sidecarListen, appListen)
	if err != nil {
		t.Fatal(err)
	}
	grace := int64(appDrain/time.Second) + 30
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: app, Name: "web", Labels: map[string]string{"app": "web"}},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: &grace,
			InitContainers:                []corev1.Container{sidecar},
			Containers: []corev1.Container{{
				Name: "app", Image: backend, ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{fmt.Sprintf("-listen=127.0.0.1:%d", appListen), "-drain=" + appDrain.String()},
				SecurityContext: restricted(),
			}},
		},
	}
	stored, err := cell.CoreV1().Pods(app).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("app pod: %v", err)
	}
	declared := stored.Spec.InitContainers
	ev.check("the API server keeps the sidecar an init container with restartPolicy Always",
		len(declared) == 1 && declared[0].Name == routes.SidecarName && declared[0].RestartPolicy != nil &&
			*declared[0].RestartPolicy == corev1.ContainerRestartPolicyAlways,
		declared)

	web := waitPod(t, app, "web", 5*time.Minute, func(p *corev1.Pod) bool { return podReady(p) })
	logs := followLog(t, app, "web", "app")
	sidecarStarted, appStarted := runningSince(web.Status.InitContainerStatuses, routes.SidecarName), runningSince(web.Status.ContainerStatuses, "app")
	ev.check("the kubelet started the sidecar before the app",
		sidecarStarted != nil && appStarted != nil && !sidecarStarted.After(appStarted.Time),
		map[string]any{"init_container_statuses": web.Status.InitContainerStatuses, "container_statuses": web.Status.ContainerStatuses})

	ip := web.Status.PodIP
	stats := "http://" + net.JoinHostPort(ip, fmt.Sprint(routes.SidecarStatsPort)) + routes.SidecarStatsPath
	// The VPC CNI applies the policies to the app pod a moment after it starts: until the
	// unlabelled reader is refused, nothing about the policy is decided.
	var refusals []probeResult
	for i := 0; ; i++ {
		r := probe(t, readers, fmt.Sprintf("unlabelled-%d", i), nil, backend, "-get="+stats, "-want=200")
		refusals = append(refusals, r)
		if r.Exit == unreached {
			break
		}
		if i == 11 {
			break
		}
		time.Sleep(5 * time.Second)
	}
	ev.check("a pod of the operator's namespace without its labels cannot reach the stats port",
		refusals[len(refusals)-1].Exit == unreached, refusals)
	elsewhere := probe(t, others, "operator-elsewhere", operatorLabels, backend, "-get="+stats, "-want=200")
	ev.check("a pod with the operator's labels in another namespace cannot reach the stats port", elsewhere.Exit == unreached, elsewhere)
	toApp := probe(t, readers, "operator-app", operatorLabels, backend,
		"-get=http://"+net.JoinHostPort(ip, fmt.Sprint(sidecarListen))+"/", "-want=200")
	ev.check("the operator's pod cannot reach the app's port", toApp.Exit == unreached, toApp)
	adminPath := probe(t, readers, "operator-admin", operatorLabels, backend,
		"-get=http://"+net.JoinHostPort(ip, fmt.Sprint(routes.SidecarStatsPort))+"/config_dump", "-want=404")
	ev.check("the stats port answers 404 to the admin's other endpoints", adminPath.Exit == answered, adminPath)
	idle := readInFlight(t, readers, "operator-idle", backend, ip)
	ev.check("the operator reads 0 requests in flight on an idle pod, without exec", idle.ok && idle.InFlight == 0, idle)

	// A client holds one request open through the sidecar.
	client := startProbe(t, clients, "held", nil, backend,
		fmt.Sprintf("-get=http://%s/hold?for=%s", net.JoinHostPort(ip, fmt.Sprint(sidecarListen)), heldFor), "-want=200",
		"-timeout="+(heldFor+appDrain).String())
	var open inFlightRead
	for i := 0; i < 10; i++ {
		open = readInFlight(t, readers, fmt.Sprintf("operator-open-%d", i), backend, ip)
		if open.ok && open.InFlight == 1 {
			break
		}
		time.Sleep(2 * time.Second)
	}
	ev.check("the operator reads the held request in flight", open.ok && open.InFlight == 1, open)

	// The pod is deleted while the request is held: the app gets SIGTERM and drains it.
	statuses := watchStatuses(t, app, "web")
	if err := cell.CoreV1().Pods(app).Delete(ctx, "web", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete the app pod: %v", err)
	}
	sigterm := logs.wait(t, "sigterm", 60*time.Second)
	draining := readInFlight(t, readers, "operator-draining", backend, ip)
	ev.check("after the app's SIGTERM the sidecar still counts the held request, and the operator reads it",
		sigterm != nil && draining.ok && draining.InFlight == 1, map[string]any{"app_sigterm": sigterm, "read": draining})

	done := waitProbe(t, clients, client, heldFor+appDrain+time.Minute)
	ev.check("the held request ends with 200 through the sidecar after the app's SIGTERM",
		done.Exit == answered && sigterm != nil && done.FinishedAt != nil && done.FinishedAt.After(sigterm.At),
		map[string]any{"client": done, "app_sigterm": sigterm})

	history := statuses.wait(t, time.Duration(grace)*time.Second+time.Minute)
	ev.artifact("app-pod-statuses.json", mustJSON(t, history))
	ev.artifact("app-log.jsonl", []byte(strings.Join(logs.lines(), "\n")))
	order := stopOrder(history)
	ev.check("the kubelet stopped the sidecar after the app, and the app drained to exit 0", order.ok, order)
}

// pinnedImageEnv is the image reference in env, which must name a digest.
func pinnedImageEnv(t *testing.T, env string) string {
	t.Helper()
	ref := os.Getenv(env)
	if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(ref) {
		t.Fatalf("%s=%q does not name an image by digest", env, ref)
	}
	return ref
}

func restricted() *corev1.SecurityContext {
	no, yes := false, true
	return &corev1.SecurityContext{
		RunAsNonRoot: &yes, AllowPrivilegeEscalation: &no,
		Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func runningSince(statuses []corev1.ContainerStatus, name string) *metav1.Time {
	for _, s := range statuses {
		if s.Name == name && s.State.Running != nil {
			return &s.State.Running.StartedAt
		}
	}
	return nil
}

// waitPod reads the pod until cond holds.
func waitPod(t *testing.T, ns, name string, d time.Duration, cond func(*corev1.Pod) bool) *corev1.Pod {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		p, err := cell.CoreV1().Pods(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err == nil && cond(p) {
			return p
		}
		if time.Now().After(deadline) {
			t.Fatalf("pod %s/%s: not within %s (last read: %v, %v)", ns, name, d, err, statusOf(p))
		}
		time.Sleep(2 * time.Second)
	}
}

func statusOf(p *corev1.Pod) any {
	if p == nil {
		return nil
	}
	return p.Status
}

// probeResult is how a probe pod ended: its exit code, what it printed and when it finished.
type probeResult struct {
	Pod        string       `json:"pod"`
	Exit       int          `json:"exit"`
	Output     string       `json:"output"`
	FinishedAt *metav1.Time `json:"finished_at,omitempty"`
}

// probe runs the proof backend once in a pod of ns with args and returns how it ended.
func probe(t *testing.T, ns, name string, labels map[string]string, image string, args ...string) probeResult {
	t.Helper()
	return waitProbe(t, ns, startProbe(t, ns, name, labels, image, args...), 3*time.Minute)
}

func startProbe(t *testing.T, ns, name string, labels map[string]string, image string, args ...string) string {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name: "probe", Image: image, ImagePullPolicy: corev1.PullIfNotPresent, Args: args,
				SecurityContext: restricted(),
			}},
		},
	}
	if _, err := cell.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("probe %s/%s: %v", ns, name, err)
	}
	return name
}

func waitProbe(t *testing.T, ns, name string, d time.Duration) probeResult {
	t.Helper()
	p := waitPod(t, ns, name, d, func(p *corev1.Pod) bool {
		return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
	})
	r := probeResult{Pod: name, Exit: -1}
	for _, c := range p.Status.ContainerStatuses {
		if c.State.Terminated != nil {
			r.Exit = int(c.State.Terminated.ExitCode)
			r.FinishedAt = &c.State.Terminated.FinishedAt
		}
	}
	raw, err := cell.CoreV1().Pods(ns).GetLogs(name, &corev1.PodLogOptions{Container: "probe"}).DoRaw(context.Background())
	if err != nil {
		t.Fatalf("log of probe %s/%s: %v", ns, name, err)
	}
	r.Output = strings.TrimSpace(string(raw))
	return r
}

// inFlightRead is what the operator's reader printed for a pod.
type inFlightRead struct {
	probeResult
	InFlight int64 `json:"in_flight"`
	ok       bool
}

// readInFlight reads the requests in flight on the pod at ip from a pod with the operator's
// labels, through the operator's own reader.
func readInFlight(t *testing.T, ns, name, image, ip string) inFlightRead {
	t.Helper()
	r := inFlightRead{probeResult: probe(t, ns, name, operatorLabels, image, "-inflight="+ip)}
	var out struct {
		InFlight *int64 `json:"in_flight"`
	}
	if r.Exit == answered && json.Unmarshal([]byte(r.Output), &out) == nil && out.InFlight != nil {
		r.InFlight, r.ok = *out.InFlight, true
	}
	return r
}

// appEvent is one line the proof backend logs: serving, sigterm.
type appEvent struct {
	Event string    `json:"event"`
	At    time.Time `json:"at"`
}

// podLog follows a container's log, which is gone once its pod is.
type podLog struct {
	mu   sync.Mutex
	all  []string
	seen map[string]*appEvent
}

func followLog(t *testing.T, ns, pod, container string) *podLog {
	t.Helper()
	stream, err := cell.CoreV1().Pods(ns).GetLogs(pod, &corev1.PodLogOptions{Container: container, Follow: true}).Stream(context.Background())
	if err != nil {
		t.Fatalf("follow the log of %s/%s: %v", ns, pod, err)
	}
	l := &podLog{seen: map[string]*appEvent{}}
	go func() {
		defer func() { _ = stream.Close() }()
		s := bufio.NewScanner(stream)
		for s.Scan() {
			line := s.Text()
			var e appEvent
			l.mu.Lock()
			l.all = append(l.all, line)
			if json.Unmarshal([]byte(line), &e) == nil && e.Event != "" {
				l.seen[e.Event] = &e
			}
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *podLog) wait(t *testing.T, event string, d time.Duration) *appEvent {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		e := l.seen[event]
		l.mu.Unlock()
		if e != nil {
			return e
		}
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

func (l *podLog) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.all...)
}

// statusWatch keeps every status of a pod the API server stores, until it deletes the pod.
type statusWatch struct {
	done    chan struct{}
	history []corev1.PodStatus
}

func watchStatuses(t *testing.T, ns, name string) *statusWatch {
	t.Helper()
	w, err := cell.CoreV1().Pods(ns).Watch(context.Background(), metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", name).String(),
	})
	if err != nil {
		t.Fatalf("watch pod %s/%s: %v", ns, name, err)
	}
	sw := &statusWatch{done: make(chan struct{})}
	go func() {
		defer close(sw.done)
		defer w.Stop()
		for ev := range w.ResultChan() {
			p, ok := ev.Object.(*corev1.Pod)
			if !ok {
				continue
			}
			sw.history = append(sw.history, p.Status)
			if ev.Type == watch.Deleted {
				return
			}
		}
	}()
	return sw
}

func (sw *statusWatch) wait(t *testing.T, d time.Duration) []corev1.PodStatus {
	t.Helper()
	select {
	case <-sw.done:
		return sw.history
	case <-time.After(d):
		t.Fatalf("the app pod was not deleted within %s", d)
		return nil
	}
}

// stopResult is the order in which the kubelet stopped the app pod's containers.
type stopResult struct {
	ok              bool
	AppExit         *int32       `json:"app_exit"`
	AppFinished     *metav1.Time `json:"app_finished_at"`
	SidecarFinished *metav1.Time `json:"sidecar_finished_at"`
	// SidecarDownFirst is a stored status in which the sidecar had stopped and the app had not.
	SidecarDownFirst bool `json:"sidecar_down_while_app_ran"`
}

func stopOrder(history []corev1.PodStatus) stopResult {
	var r stopResult
	for _, s := range history {
		var app, side *corev1.ContainerStateTerminated
		appRunning := false
		for _, c := range s.ContainerStatuses {
			if c.Name == "app" {
				app = c.State.Terminated
				appRunning = c.State.Running != nil
			}
		}
		for _, c := range s.InitContainerStatuses {
			if c.Name == routes.SidecarName {
				side = c.State.Terminated
			}
		}
		if side != nil && appRunning {
			r.SidecarDownFirst = true
		}
		if app != nil {
			r.AppExit, r.AppFinished = &app.ExitCode, &app.FinishedAt
		}
		if side != nil {
			r.SidecarFinished = &side.FinishedAt
		}
	}
	r.ok = !r.SidecarDownFirst && r.AppExit != nil && *r.AppExit == 0 && r.AppFinished != nil &&
		r.SidecarFinished != nil && !r.SidecarFinished.Before(r.AppFinished)
	return r
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
