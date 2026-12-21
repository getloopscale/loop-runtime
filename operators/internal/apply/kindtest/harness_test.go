// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

// Package kindtest runs the apply package against a real cell in kind: Kubernetes v1.34.11,
// Argo Rollouts, Traefik, KEDA, External Secrets and cert-manager, installed by
// infra/tests/kind/operator-apply/install.sh. The tests measure traffic through Traefik on
// 127.0.0.1:30443.
package kindtest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

// echoImage answers every request with the text of its -text argument.
const echoImage = "mirror.gcr.io/hashicorp/http-echo:1.0@sha256:fcb75f691c8b0414d670ae570240cbf95502cc18a9ba57e982ecac589760a186"

const (
	trafficAddr = "127.0.0.1:30443"
	echoPort    = 5678
)

var (
	restConfig *rest.Config
	scheme     = runtime.NewScheme()
	// kindNode is the docker container of the cluster's node, for the audit log.
	kindNode = os.Getenv("KIND_NODE")
)

func TestMain(m *testing.M) {
	if kindNode == "" {
		fmt.Fprintln(os.Stderr, "KIND_NODE must name the kind node container (install.sh: <cluster>-control-plane)")
		os.Exit(2)
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg, err := config.GetConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "kubeconfig:", err)
		os.Exit(2)
	}
	cfg.QPS, cfg.Burst = 200, 400
	cfg.Timeout = 20 * time.Second
	apply.SendAuditIDs(cfg)
	restConfig = cfg
	os.Exit(m.Run())
}

// countingClient counts the writes that reach the API server; dry runs are not writes.
type countingClient struct {
	client.Client
	mu     sync.Mutex
	writes int
	// failAt, when positive, makes the failAt-th write fail before it is sent (crash) or
	// after the API server accepted it (lost response).
	failAt       int
	loseResponse bool
	// written names every object a write was sent for, as Kind/name.
	written []string
}

var errCrash = fmt.Errorf("operator crashed (injected)")

func (c *countingClient) count(dry bool, name string) (int, bool) {
	if dry {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.written = append(c.written, name)
	return c.writes, c.failAt > 0 && c.writes == c.failAt
}

func (c *countingClient) write(dry bool, name string, do func() error) error {
	_, fail := c.count(dry, name)
	if fail && !c.loseResponse {
		return errCrash
	}
	err := do()
	if fail {
		return errCrash
	}
	return err
}

func isDryApply(opts []client.ApplyOption) bool {
	o := &client.ApplyOptions{}
	o.ApplyOptions(opts)
	return len(o.DryRun) > 0
}

func (c *countingClient) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	name := "?"
	if u, ok := obj.(interface {
		GetKind() string
		GetName() string
	}); ok {
		name = u.GetKind() + "/" + u.GetName()
	}
	return c.write(isDryApply(opts), name, func() error { return c.Client.Apply(ctx, obj, opts...) })
}

func (c *countingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return c.write(false, objectName(obj), func() error { return c.Client.Create(ctx, obj, opts...) })
}

func (c *countingClient) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	return c.write(false, objectName(obj), func() error { return c.Client.Patch(ctx, obj, p, opts...) })
}

func (c *countingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	return c.write(false, objectName(obj), func() error { return c.Client.Update(ctx, obj, opts...) })
}

func (c *countingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return c.write(false, objectName(obj), func() error { return c.Client.Delete(ctx, obj, opts...) })
}

func objectName(obj client.Object) string {
	return obj.GetObjectKind().GroupVersionKind().Kind + "/" + obj.GetName()
}

// Written returns the objects the writes were sent for.
func (c *countingClient) Written() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.written...)
}

func (c *countingClient) Writes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

func newClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// env is one environment namespace with an applier whose writes are counted.
type env struct {
	t       *testing.T
	ns      string
	raw     client.Client
	writer  *countingClient
	applier *apply.Applier
}

// newEnv creates a namespace and an applier for owner revision 1. The journal lives in the
// namespace; a new applier built on it plays the operator after a restart.
func newEnv(t *testing.T, name string) *env {
	t.Helper()
	ctx := context.Background()
	raw := newClient(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := raw.Create(ctx, ns); err != nil {
		t.Fatalf("namespace %s: %v", name, err)
	}
	e := &env{t: t, ns: name, raw: raw}
	e.restart(1, 0, false)
	return e
}

const ownerUID = "5f0c3c1e-0000-4000-8000-00000000e001"

// restart builds a fresh applier on the same journal, as a new operator process would, with
// the next write numbered failAt failing.
func (e *env) restart(revision int64, failAt int, loseResponse bool) {
	e.writer = &countingClient{Client: e.raw, failAt: failAt, loseResponse: loseResponse}
	e.applier = &apply.Applier{
		Writer:  e.writer,
		Reader:  e.raw,
		Journal: &apply.ConfigMapJournal{Client: e.raw, Reader: e.raw, Namespace: e.ns, Name: "operator-journal"},
		Audit:   auditLog{},
		// The client times out at 20 s (TestMain) and kube-apiserver at its default 60 s.
		NotReceivedAfter: 90 * time.Second,
		Owner:            apply.Owner{UID: ownerUID, Revision: revision},
	}
}

// applyAll reconciles until the desired set is applied, as the controller would: a write
// refused because the object changed since it was read (resourceVersion precondition), or an
// object still being deleted, sends the reconcile back to the queue. Any other error ends it.
func (e *env) applyAll(ctx context.Context, desired []apply.Desired) error {
	deadline := time.Now().Add(2 * time.Minute)
	for requeues := 0; ; requeues++ {
		err := e.reconcileOnce(ctx, desired)
		var pre *apply.PreconditionError
		if !errors.As(err, &pre) && !errors.Is(err, apply.ErrTerminating) {
			if requeues > 0 {
				e.t.Logf("reconcile settled after %d requeues", requeues)
			}
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("still requeued after 2 minutes: %w", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// reconcileOnce applies every desired child in order, then prunes what the owner no longer wants.
func (e *env) reconcileOnce(ctx context.Context, desired []apply.Desired) error {
	// Operations without evidence of their end stay in the journal; applying again is safe,
	// because every write is conditional on what is read now.
	if _, err := e.applier.Resolve(ctx); err != nil {
		return err
	}
	for _, d := range desired {
		if _, err := e.applier.Apply(ctx, d); err != nil {
			return err
		}
	}
	return e.applier.Prune(ctx, e.ns, ownedKinds, desired)
}

var (
	gvkConfigMap      = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	gvkService        = schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	gvkDeployment     = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	gvkRollout        = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Rollout"}
	gvkTraefikService = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "TraefikService"}
	gvkIngressRoute   = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRoute"}
	gvkHPA            = schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}
	gvkScaledObject   = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}
	gvkSecretStore    = schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "SecretStore"}
	gvkExternalSecret = schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"}
	gvkIssuer         = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	gvkCertificate    = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
)

// ownedKinds is the dependency order of the children; Prune walks it backwards.
var ownedKinds = []schema.GroupVersionKind{
	gvkConfigMap, gvkSecretStore, gvkExternalSecret, gvkIssuer, gvkCertificate,
	gvkService, gvkTraefikService, gvkRollout, gvkDeployment, gvkHPA, gvkScaledObject, gvkIngressRoute,
}

func object(gvk schema.GroupVersionKind, ns, name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(ns)
	u.SetName(name)
	if spec != nil {
		u.Object["spec"] = spec
	}
	return u
}

func host(ns string) string { return "web." + ns + ".test" }

// server is the desired set of one server with a canary, in the shape the renderer emits
// (api/internal/manifests/renderer_rollout.go): stable and canary Services, the weighted
// TraefikService Argo Rollouts drives, the Rollout and the IngressRoute.
type server struct {
	ns       string
	text     string // what the pods answer
	replicas int64  // 0 leaves spec.replicas to an autoscaler
}

func (s server) services() []apply.Desired {
	var out []apply.Desired
	for _, name := range []string{"web-stable", "web-canary"} {
		out = append(out, apply.Desired{
			Object: object(gvkService, s.ns, name, map[string]any{
				"selector": map[string]any{"app": "web"},
				"ports":    []any{map[string]any{"name": "http", "port": int64(80), "targetPort": int64(echoPort), "protocol": "TCP"}},
			}),
			// Argo Rollouts adds its template hash to the selector, an atomic map.
			CreateOnly: [][]string{{"spec", "selector"}},
		})
	}
	return out
}

func (s server) weighted() apply.Desired {
	return apply.Desired{
		Object: object(gvkTraefikService, s.ns, "web", map[string]any{
			"weighted": map[string]any{"services": []any{
				map[string]any{"name": "web-stable", "port": int64(80), "weight": int64(100)},
				map[string]any{"name": "web-canary", "port": int64(80), "weight": int64(0)},
			}},
		}),
		// Argo Rollouts writes the weights in this list, which server side apply treats as atomic.
		CreateOnly: [][]string{{"spec", "weighted", "services"}},
	}
}

func (s server) route(target map[string]any) apply.Desired {
	return apply.Desired{Object: object(gvkIngressRoute, s.ns, "web", map[string]any{
		"entryPoints": []any{"websecure"},
		"routes": []any{map[string]any{
			"match":    "Host(`" + host(s.ns) + "`)",
			"kind":     "Rule",
			"services": []any{target},
		}},
		"tls": map[string]any{},
	})}
}

func (s server) weightedRoute() apply.Desired {
	return s.route(map[string]any{"name": "web", "kind": "TraefikService"})
}

func (s server) fallbackRoute() apply.Desired {
	return s.route(map[string]any{"name": "web-stable", "port": int64(80)})
}

func podTemplate(app, text string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"app": app}},
		"spec": map[string]any{
			"terminationGracePeriodSeconds": int64(5),
			"containers": []any{map[string]any{
				"name":  "echo",
				"image": echoImage,
				"args":  []any{"-text=" + text, fmt.Sprintf("-listen=:%d", echoPort)},
				"ports": []any{map[string]any{"containerPort": int64(echoPort), "name": "http"}},
				"readinessProbe": map[string]any{
					"httpGet":       map[string]any{"path": "/", "port": int64(echoPort)},
					"periodSeconds": int64(1),
				},
				"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}},
			}},
		},
	}
}

func (s server) rollout() apply.Desired {
	spec := map[string]any{
		"revisionHistoryLimit": int64(3),
		"selector":             map[string]any{"matchLabels": map[string]any{"app": "web"}},
		"template":             podTemplate("web", s.text),
		"strategy": map[string]any{"canary": map[string]any{
			"stableService":         "web-stable",
			"canaryService":         "web-canary",
			"scaleDownDelaySeconds": int64(30),
			"trafficRouting":        map[string]any{"traefik": map[string]any{"weightedTraefikServiceName": "web"}},
			"steps": []any{
				map[string]any{"setWeight": int64(20)},
				map[string]any{"pause": map[string]any{}},
				map[string]any{"setWeight": int64(50)},
				map[string]any{"pause": map[string]any{}},
			},
		}},
	}
	if s.replicas > 0 {
		spec["replicas"] = s.replicas
	}
	return apply.Desired{Object: object(gvkRollout, s.ns, "web", spec)}
}

// desired returns the server in dependency order.
func (s server) desired() []apply.Desired {
	out := []apply.Desired{configMap(s.ns, "web-config", s.text)}
	out = append(out, s.services()...)
	out = append(out, s.weighted(), s.rollout(), s.weightedRoute())
	return out
}

func configMap(ns, name, value string) apply.Desired {
	cm := object(gvkConfigMap, ns, name, nil)
	cm.Object["data"] = map[string]any{"value": value}
	return apply.Desired{Object: cm}
}

func worker(ns, name, text string) apply.Desired {
	return apply.Desired{Object: object(gvkDeployment, ns, name, map[string]any{
		"replicas": int64(1),
		"selector": map[string]any{"matchLabels": map[string]any{"app": name}},
		"template": podTemplate(name, text),
	})}
}

// traffic sends requests through Traefik and counts the answers.
type traffic struct {
	host     string
	mu       sync.Mutex
	answers  map[string]int
	failures int
	first    string
	// allFailures and firstEver count every failure since the start; reset leaves them.
	allFailures int
	firstEver   string
	stop        context.CancelFunc
	done        chan struct{}
}

func startTraffic(t *testing.T, host string) *traffic {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tr := &traffic{host: host, answers: map[string]int{}, stop: cancel, done: make(chan struct{})}
	hc := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			// Traefik's default certificate in the test cluster.
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true, ServerName: host}, //nolint:gosec // test cluster
			MaxIdleConnsPerHost: 8,
		},
	}
	go func() {
		defer close(tr.done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+trafficAddr+"/", nil)
			if err != nil {
				tr.fail(err.Error())
				continue
			}
			req.Host = host
			resp, err := hc.Do(req)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				tr.fail(err.Error())
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				tr.fail(fmt.Sprintf("HTTP %d %q", resp.StatusCode, strings.TrimSpace(string(body))))
				continue
			}
			tr.mu.Lock()
			tr.answers[strings.TrimSpace(string(body))]++
			tr.mu.Unlock()
		}
	}()
	t.Cleanup(tr.Stop)
	return tr
}

func (tr *traffic) fail(msg string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.failures++
	tr.allFailures++
	if tr.firstEver == "" {
		tr.firstEver = time.Now().UTC().Format(time.RFC3339Nano) + " " + msg
	}
	if tr.first == "" {
		tr.first = time.Now().UTC().Format(time.RFC3339Nano) + " " + msg
	}
}

func (tr *traffic) Stop() {
	tr.stop()
	<-tr.done
}

// window counts the answers of the next n successful requests, with the failures among them.
type window struct {
	answers  map[string]int
	failures int
	first    string
}

func (w window) total() int {
	n := 0
	for _, c := range w.answers {
		n += c
	}
	return n
}

func (w window) share(text string) float64 {
	if w.total() == 0 {
		return 0
	}
	return float64(w.answers[text]) / float64(w.total())
}

func (tr *traffic) snapshot() window {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	w := window{answers: map[string]int{}, failures: tr.failures, first: tr.first}
	for k, v := range tr.answers {
		w.answers[k] = v
	}
	return w
}

// reset zeroes the counters and returns what they held.
func (tr *traffic) reset() window {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	w := window{answers: tr.answers, failures: tr.failures, first: tr.first}
	tr.answers, tr.failures, tr.first = map[string]int{}, 0, ""
	return w
}

// measure resets the counters and waits for n successful answers.
func (tr *traffic) measure(t *testing.T, n int) window {
	t.Helper()
	tr.reset()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		if w := tr.snapshot(); w.total() >= n {
			return w
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("fewer than %d answers in 2 minutes: %+v", n, tr.snapshot())
	return window{}
}

// failuresSince returns the failures counted since the start, with the first of them.
func (tr *traffic) failuresSince() (int, string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.allFailures, tr.firstEver
}

// waitAnswering waits until 50 requests in a row succeed and returns how long that took.
func waitAnswering(t *testing.T, tr *traffic) time.Duration {
	t.Helper()
	start := time.Now()
	waitFor(t, 3*time.Minute, "the route to answer again", func() (bool, error) {
		w := tr.measure(t, 50)
		return w.failures == 0, fmt.Errorf("%+v", w)
	})
	return time.Since(start)
}

// waitFor polls cond until it holds or the timeout passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if ok {
			return
		}
		last = err
		time.Sleep(time.Second)
	}
	t.Fatalf("timed out after %s waiting for %s (last error: %v)", timeout, what, last)
}

func get(t *testing.T, c client.Client, gvk schema.GroupVersionKind, ns, name string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
		t.Fatalf("get %s %s/%s: %v", gvk.Kind, ns, name, err)
	}
	return u
}

func rolloutPhase(t *testing.T, c client.Client, ns string) (phase string, step int64, stableRS, currentHash string) {
	r := get(t, c, gvkRollout, ns, "web")
	phase, _, _ = unstructured.NestedString(r.Object, "status", "phase")
	step, _, _ = unstructured.NestedInt64(r.Object, "status", "currentStepIndex")
	stableRS, _, _ = unstructured.NestedString(r.Object, "status", "stableRS")
	currentHash, _, _ = unstructured.NestedString(r.Object, "status", "currentPodHash")
	return
}

// waitHealthy waits for the Rollout to be Healthy on its current template.
func waitHealthy(t *testing.T, c client.Client, ns string) {
	t.Helper()
	waitFor(t, 4*time.Minute, "Rollout Healthy", func() (bool, error) {
		phase, _, stable, current := rolloutPhase(t, c, ns)
		return phase == "Healthy" && stable == current, fmt.Errorf("phase %s, stable %s, current %s", phase, stable, current)
	})
}

// waitServing waits until the route answers want on 50 requests in a row.
func waitServing(t *testing.T, tr *traffic, want string) {
	t.Helper()
	waitFor(t, 3*time.Minute, "route serving "+want, func() (bool, error) {
		w := tr.measure(t, 50)
		return w.failures == 0 && w.answers[want] == w.total(), fmt.Errorf("%+v", w)
	})
}

// weights reads the weights the TraefikService holds, by service name.
func weights(t *testing.T, c client.Client, ns string) map[string]int64 {
	t.Helper()
	ts := get(t, c, gvkTraefikService, ns, "web")
	list, _, err := unstructured.NestedSlice(ts.Object, "spec", "weighted", "services")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("weighted service entry %v is not an object", item)
		}
		w, ok := m["weight"].(int64)
		if !ok {
			t.Fatalf("weighted service entry %v has no integer weight", m)
		}
		out[fmt.Sprint(m["name"])] = w
	}
	return out
}

// promote releases the indefinite pause the Rollout waits in, as `kubectl argo rollouts
// promote` does: it clears the pause conditions through the status subresource.
func promote(t *testing.T, c client.Client, ns string) {
	t.Helper()
	r := object(gvkRollout, ns, "web", nil)
	if err := c.Status().Patch(context.Background(), r, client.RawPatch("application/merge-patch+json",
		[]byte(`{"status":{"pauseConditions":null}}`))); err != nil {
		t.Fatalf("promote: %v", err)
	}
}

// waitStep waits for the Rollout to pause at step index.
func waitStep(t *testing.T, c client.Client, ns string, index int64) {
	t.Helper()
	waitFor(t, 4*time.Minute, fmt.Sprintf("Rollout paused at step %d", index), func() (bool, error) {
		phase, step, _, _ := rolloutPhase(t, c, ns)
		return phase == "Paused" && step == index, fmt.Errorf("phase %s, step %d", phase, step)
	})
}

// auditLog reads the API server audit log from the kind node.
type auditLog struct{}

func (auditLog) Outcome(ctx context.Context, auditID string) (int, bool, error) {
	out, err := exec.CommandContext(ctx, "docker", "exec", kindNode, "cat", "/var/log/kubernetes/audit/audit.log").Output()
	if err != nil {
		return 0, false, fmt.Errorf("read the audit log: %w", err)
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(auditID)) {
			continue
		}
		var ev struct {
			AuditID        string `json:"auditID"`
			Stage          string `json:"stage"`
			ResponseStatus struct {
				Code int `json:"code"`
			} `json:"responseStatus"`
		}
		if err := json.Unmarshal(line, &ev); err != nil {
			return 0, false, fmt.Errorf("audit line: %w", err)
		}
		if ev.AuditID == auditID && ev.Stage == "ResponseComplete" {
			return ev.ResponseStatus.Code, true, nil
		}
	}
	return 0, false, sc.Err()
}
