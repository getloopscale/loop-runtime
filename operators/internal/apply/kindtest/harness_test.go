// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build kind

// Package kindtest runs the apply package against a real cell in kind: Kubernetes v1.34.11,
// Argo Rollouts, Traefik, KEDA, External Secrets and cert-manager, installed by
// infra/tests/kind/operator-apply/install.sh. The tests measure traffic through Traefik on
// 127.0.0.1:30443.
package kindtest

import (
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
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/getloopscale/loop-runtime/operators/api/objectcontract"
	"github.com/getloopscale/loop-runtime/operators/internal/apply"
)

// echoImage answers every request with the text of its -text argument.
const echoImage = "mirror.gcr.io/hashicorp/http-echo:1.0@sha256:fcb75f691c8b0414d670ae570240cbf95502cc18a9ba57e982ecac589760a186"

const (
	trafficAddr = "127.0.0.1:30443"
	echoPort    = 5678
	// platformNamespace holds the journals, outside every namespace a test removes.
	platformNamespace = "loop-runtime-system"
)

var (
	restConfig *rest.Config
	scheme     = runtime.NewScheme()
	// kindNode is the docker container of the cluster's node, for the audit log.
	kindNode = os.Getenv("KIND_NODE")
	// operatorConfig authenticates as the operator: a ServiceAccount of its own, as in a
	// cell, so its requests are told apart from the tests' own (fixtures, other writers).
	operatorConfig *rest.Config
	// operatorIdentity is the user the operator's requests are authenticated as: the
	// identity its audit events are tied to and the one the create-uid webhook fences.
	operatorIdentity string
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
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}}
	if err := c.Create(context.Background(), ns); err != nil && !apierrors.IsAlreadyExists(err) {
		fmt.Fprintln(os.Stderr, "platform namespace:", err)
		os.Exit(2)
	}
	ctx := context.Background()
	operatorConfig, operatorIdentity, err = serviceAccountConfig(ctx, c, cfg, "loop-runtime-operator")
	if err != nil {
		fmt.Fprintln(os.Stderr, "operator identity:", err)
		os.Exit(2)
	}
	webhookConfig, webhookIdentity, err := serviceAccountConfig(ctx, c, cfg, "loop-runtime-create-uid")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create-uid webhook identity:", err)
		os.Exit(2)
	}
	unprotect, err := protectJournals(ctx, c, []string{operatorIdentity, webhookIdentity})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	webhookClient, err := client.New(webhookConfig, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	stop, err := startCreateUIDWebhook(ctx, c, webhookClient, auditLog{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "create-uid webhook:", err)
		os.Exit(2)
	}
	code := m.Run()
	stop()
	unprotect()
	os.Exit(code)
}

// countingClient counts the writes that reach the API server, the journal's included; dry
// runs are not writes. It can make one write fail: before it is sent (the operator crashed),
// or after the API server accepted it (the answer was lost). A write the API server refused
// returns its real error, never the injected one.
type countingClient struct {
	client.Client
	mu     sync.Mutex
	writes int
	failAt int
	// failOn, when set, makes the write it names fail instead of the one numbered failAt.
	failOn       writePoint
	loseResponse bool
	written      []string
	// outcomes holds, for each write in written, what the API server answered: ok,
	// conflict, error, or "not sent" for the one the fault stopped before sending.
	outcomes []string
	// injected names the write the fault hit, and whether it reached the API server.
	injected        string
	injectedSent    bool
	injectedOutcome string
	// conflictOn, conflicts and bump inject conflicts deterministically: before each of the
	// next conflicts writes named conflictOn is sent, bump changes the object it writes, so
	// the write's precondition fails.
	conflictOn string
	conflicts  int
	bump       func() error
	// holdName, held and release suspend one write (holdWrite).
	holdName string
	held     chan struct{}
	release  chan struct{}
}

var errCrash = fmt.Errorf("operator crashed (injected)")

// count records a write about to be sent and returns its index, and whether the fault hits
// it. Writes may run concurrently: each answer is recorded at its own index.
func (c *countingClient) count(name string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.written = append(c.written, name)
	c.outcomes = append(c.outcomes, "")
	idx := len(c.written) - 1
	if c.failOn.name != "" {
		occ := 0
		for _, w := range c.written {
			if w == name {
				occ++
			}
		}
		return idx, name == c.failOn.name && occ == c.failOn.occurrence
	}
	return idx, c.failAt > 0 && c.writes == c.failAt
}

// writePoint names one write of a run: what it writes, which attempt of that it is, and
// what the API server answered it.
type writePoint struct {
	name       string
	occurrence int
	outcome    string
}

func (p writePoint) String() string {
	return fmt.Sprintf("%s (attempt %d, %s)", p.name, p.occurrence, p.outcome)
}

// pointsOf names every write of a run by what it writes, its attempt and its answer.
func pointsOf(written, outcomes []string) []writePoint {
	seen := map[string]int{}
	var out []writePoint
	for i, w := range written {
		seen[w]++
		p := writePoint{name: w, occurrence: seen[w]}
		if i < len(outcomes) {
			p.outcome = outcomes[i]
		}
		out = append(out, p)
	}
	return out
}

// holdWrite suspends the next write named name, after its journal Begin and before it is
// sent, until release is closed; held is closed when it stops there.
func (c *countingClient) holdWrite(name string) (held, release chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.holdName, c.held, c.release = name, make(chan struct{}), make(chan struct{})
	return c.held, c.release
}

func (c *countingClient) waitIfHeld(dry bool, name string) {
	if dry {
		return
	}
	c.mu.Lock()
	match := c.holdName != "" && c.holdName == name
	held, release := c.held, c.release
	if match {
		c.holdName = ""
	}
	c.mu.Unlock()
	if match {
		close(held)
		<-release
	}
}

func (c *countingClient) write(dry bool, name string, do func() error) error {
	c.waitIfHeld(dry, name)
	if dry {
		return do()
	}
	if err := c.injectConflict(name); err != nil {
		return err
	}
	idx, fail := c.count(name)
	if !fail {
		err := do()
		c.outcome(idx, outcomeOf(err))
		return err
	}
	if !c.loseResponse {
		c.outcome(idx, "not sent")
		c.mark(name, false, "not sent")
		return errCrash
	}
	// The request is sent and the process dies before it reads the answer, whatever the
	// answer is: a refused write (a conflict, say) is lost the same way. What it answered
	// is recorded, for the test to compare with the run it reproduces.
	result := outcomeOf(do())
	c.outcome(idx, result)
	c.mark(name, true, result)
	return errCrash
}

// injectConflict changes the object before the write named name is sent, while conflicts
// remain to inject.
func (c *countingClient) injectConflict(name string) error {
	c.mu.Lock()
	inject := c.conflicts > 0 && name == c.conflictOn
	if inject {
		c.conflicts--
	}
	c.mu.Unlock()
	if !inject {
		return nil
	}
	if err := c.bump(); err != nil {
		return fmt.Errorf("inject a conflict before %s: %w", name, err)
	}
	return nil
}

// ConflictsLeft returns the programmed conflicts no write consumed.
func (c *countingClient) ConflictsLeft() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conflicts
}

func outcomeOf(err error) string {
	switch {
	case err == nil:
		return "ok"
	case apierrors.IsConflict(err):
		return "conflict"
	default:
		return "error"
	}
}

func (c *countingClient) outcome(idx int, o string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outcomes[idx] = o
}

func (c *countingClient) mark(name string, sent bool, outcome string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.injected, c.injectedSent, c.injectedOutcome = name, sent, outcome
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
	return c.write(isDryApply(opts), "apply "+name, func() error { return c.Client.Apply(ctx, obj, opts...) })
}

func (c *countingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return c.write(false, "create "+objectName(obj), func() error { return c.Client.Create(ctx, obj, opts...) })
}

func (c *countingClient) Patch(ctx context.Context, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	return c.write(false, "patch "+objectName(obj), func() error { return c.Client.Patch(ctx, obj, p, opts...) })
}

func (c *countingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	name := "update " + objectName(obj)
	if cm, ok := obj.(*corev1.ConfigMap); ok && strings.HasPrefix(cm.Name, "journal-") {
		name = c.journalChange(ctx, cm)
	}
	return c.write(false, name, func() error { return c.Client.Update(ctx, obj, opts...) })
}

// journalChange names a write of the journal by what it changes: the operation it begins or
// completes, or the value it sets.
func (c *countingClient) journalChange(ctx context.Context, next *corev1.ConfigMap) string {
	prev := &corev1.ConfigMap{}
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(next), prev); err != nil {
		return "journal ?"
	}
	describe := func(raw string) string {
		var op apply.Operation
		if json.Unmarshal([]byte(raw), &op) != nil {
			return "?"
		}
		return fmt.Sprintf("%s %s/%s", op.Kind, op.Ref.GVK.Kind, op.Ref.Name)
	}
	var parts []string
	for k, v := range next.Data {
		if _, had := prev.Data[k]; !had && strings.HasPrefix(k, "pending.") {
			parts = append(parts, "begin "+describe(v))
		}
	}
	for k, v := range prev.Data {
		if _, has := next.Data[k]; !has && strings.HasPrefix(k, "pending.") {
			parts = append(parts, "complete "+describe(v))
		}
	}
	for k, v := range next.Data {
		if (strings.HasPrefix(k, "state.") || strings.HasPrefix(k, "derived.") || strings.HasPrefix(k, "protect.") ||
			strings.HasPrefix(k, "diagnosis.") || strings.HasPrefix(k, "revision")) && prev.Data[k] != v {
			parts = append(parts, "set "+k)
		}
	}
	for k := range prev.Data {
		if _, has := next.Data[k]; !has && !strings.HasPrefix(k, "pending.") {
			parts = append(parts, "drop "+k)
		}
	}
	sort.Strings(parts)
	if len(parts) == 0 {
		return "journal (no change)"
	}
	return "journal " + strings.Join(parts, "; ")
}

func (c *countingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return c.write(false, "delete "+objectName(obj), func() error { return c.Client.Delete(ctx, obj, opts...) })
}

func objectName(obj client.Object) string {
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if kind == "" {
		if _, ok := obj.(*corev1.ConfigMap); ok {
			kind = "ConfigMap"
		}
	}
	return kind + "/" + obj.GetName()
}

// Written returns the writes sent, as "verb Kind/name".
func (c *countingClient) Written() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.written...)
}

// Points returns the writes of the run, named with their attempt and answer.
func (c *countingClient) Points() []writePoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return pointsOf(c.written, c.outcomes)
}

// InjectedOutcome is what the API server answered the write the fault hit ("not sent"
// when it never reached it).
func (c *countingClient) InjectedOutcome() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.injectedOutcome
}

func (c *countingClient) Writes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

func (c *countingClient) Injected() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.injected, c.injectedSent
}

// journalName names the journal of an environment namespace, as the create-uid webhook's
// fence finds it.
func journalName(namespace string) string { return "journal-" + namespace }

// controller is the journal as the tenant controller (the operator) reaches it.
func (e *env) controller() *apply.ConfigMapJournal {
	return &apply.ConfigMapJournal{Client: e.op, Reader: e.raw, Namespace: platformNamespace, Name: e.journal}
}

func newOperatorClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(operatorConfig, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newClient(t *testing.T) client.Client {
	t.Helper()
	c, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// env is one environment namespace, with its journal in the platform namespace and an
// applier whose writes are counted.
type env struct {
	t  *testing.T
	ns string
	// raw is the tests' own client (fixtures, other writers); op authenticates as the
	// operator, the only identity, with the webhook's, that writes the journal.
	raw     client.Client
	op      client.Client
	writer  *countingClient
	applier *apply.Applier
	journal string
	audit   apply.AuditLog
}

// newEnv creates a namespace, opens the journal of generation 1 and builds an applier for
// owner revision 1. A new applier built on the same journal plays the operator after a
// restart.
func newEnv(t *testing.T, name string) *env {
	t.Helper()
	ctx := context.Background()
	raw := newClient(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := raw.Create(ctx, ns); err != nil {
		t.Fatalf("namespace %s: %v", name, err)
	}
	e := &env{t: t, ns: name, raw: raw, op: newOperatorClient(t), journal: journalName(name), audit: auditLog{}}
	j := e.controller()
	if err := j.Open(ctx, 1); err != nil {
		t.Fatal(err)
	}
	e.restart(1, 0, false)
	return e
}

const ownerUID = "5f0c3c1e-0000-4000-8000-00000000e001"

// restart builds a fresh applier on the same journal, as a new operator process would, with
// the next write numbered failAt failing (the journal's writes count too).
func (e *env) restart(revision int64, failAt int, loseResponse bool) {
	e.restartAt(revision, failAt, writePoint{}, loseResponse)
}

// restartOn is restart with the write named by p failing.
func (e *env) restartOn(revision int64, p writePoint, loseResponse bool) {
	e.restartAt(revision, 0, p, loseResponse)
}

func (e *env) restartAt(revision int64, failAt int, p writePoint, loseResponse bool) {
	// The controller authorizes the revision the process writes as, unless a newer one is
	// already authorized: then the process plays a stale writer, which the journal refuses.
	j := e.controller()
	if err := j.Authorize(context.Background(), 1, revision); err != nil && !errors.Is(err, apply.ErrStaleRevision) {
		e.t.Fatalf("authorize revision %d: %v", revision, err)
	}
	e.writer = &countingClient{Client: e.op, failAt: failAt, failOn: p, loseResponse: loseResponse}
	e.applier = &apply.Applier{
		Writer:     e.writer,
		Reader:     e.raw,
		Journal:    &apply.ConfigMapJournal{Client: e.writer, Reader: e.raw, Namespace: platformNamespace, Name: e.journal},
		Audit:      e.audit,
		Identity:   operatorIdentity,
		Owner:      apply.Owner{UID: ownerUID, Revision: revision},
		Generation: 1,
	}
}

// applyAll reconciles until the desired set is applied, as the controller would: a write
// refused because the object changed since it was read (resourceVersion precondition), or an
// object still being deleted, sends the reconcile back to the queue. Any other error ends it.
func (e *env) applyAll(ctx context.Context, desired []apply.Desired) error {
	deadline := time.Now().Add(2 * time.Minute)
	for requeues := 0; ; requeues++ {
		err := e.reconcileOnce(ctx, desired)
		if errors.Is(err, errCrash) {
			// A process that crashed does not requeue, even when the write it died on was
			// itself refused (a precondition failure joined to the crash of its Complete).
			return err
		}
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

// reconcileOnce resolves what earlier processes left open, applies every desired child in
// order, then prunes what the owner no longer wants.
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
	_, err := e.applier.Prune(ctx, e.ns, desired)
	return err
}

var (
	gvkConfigMap      = schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}
	gvkService        = schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	gvkPod            = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	gvkDeployment     = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	gvkReplicaSet     = schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSet"}
	gvkRollout        = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Rollout"}
	gvkTraefikService = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "TraefikService"}
	gvkIngressRoute   = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "IngressRoute"}
	gvkMiddleware     = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}
	gvkHPA            = schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}
	gvkScaledObject   = schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"}
	gvkSecretStore    = schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "SecretStore"}
	gvkExternalSecret = schema.GroupVersionKind{Group: "external-secrets.io", Version: "v1", Kind: "ExternalSecret"}
	gvkIssuer         = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Issuer"}
	gvkCertificate    = schema.GroupVersionKind{Group: "cert-manager.io", Version: "v1", Kind: "Certificate"}
)

// ownedKinds is the dependency order of the kinds the operator writes; Prune walks it
// backwards.
var ownedKinds = []schema.GroupVersionKind{
	gvkMiddleware, gvkCertificate, gvkService, gvkTraefikService, gvkRollout, gvkDeployment, gvkHPA, gvkScaledObject, gvkIngressRoute,
}

// auditedKinds is every kind an environment's absence is checked on: every namespaced kind
// of the type matrix, what the operator writes and what controllers derive from it.
var auditedKinds = func() []schema.GroupVersionKind {
	var out []schema.GroupVersionKind
	for _, k := range objectcontract.Kinds() {
		if k.Namespaced {
			out = append(out, schema.GroupVersionKind{Group: k.Group, Version: k.Version, Kind: k.Kind})
		}
	}
	return out
}()

// platformRoots are the objects the cluster itself creates in every namespace, by
// Kind/name, with who creates them. A final audit counts them as the platform's, never as
// what a release left behind.
var platformRoots = map[string]string{
	"ConfigMap/kube-root-ca.crt": "kube-controller-manager (root-ca-cert-publisher)",
}

// listKind lists every object of kind in the namespace, with no label selector. A kind the
// API server does not serve can hold no object: it is reported as not served, and the caller
// logs it.
func listKind(t *testing.T, c client.Client, ns string, kind schema.GroupVersionKind) ([]unstructured.Unstructured, bool) {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(kind.GroupVersion().WithKind(kind.Kind + "List"))
	if err := c.List(context.Background(), list, client.InNamespace(ns)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, false
		}
		t.Fatalf("list %s in %s: %v", kind.Kind, ns, err)
	}
	return list.Items, true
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

var (
	canary    = []objectcontract.Modality{objectcontract.DeliveryCanary}
	direct    = []objectcontract.Modality{objectcontract.DeliveryDirect}
	manual    = []objectcontract.Modality{objectcontract.ScalingManual}
	autoscale = []objectcontract.Modality{objectcontract.ScalingAutoscaled}
)

// server is the desired set of one server with a canary, in the shape the renderer emits
// (api/internal/manifests/renderer_rollout.go): stable and canary Services, the weighted
// TraefikService Argo Rollouts drives, the Rollout and the IngressRoute.
type server struct {
	ns       string
	text     string // what the pods answer
	replicas int64  // 0 leaves spec.replicas to an autoscaler
	// steps replaces the default canary steps (20, pause, 50, pause).
	steps []any
	// readyPort, when set, is the port the readiness probe checks instead of the serving one.
	readyPort int64
	// progressDeadline, when set, aborts the canary that does not progress in that many seconds.
	progressDeadline int64
}

func (s server) services() []apply.Desired {
	var out []apply.Desired
	for _, name := range []string{"web-stable", "web-canary"} {
		out = append(out, apply.Desired{
			Object: object(gvkService, s.ns, name, map[string]any{
				"selector": map[string]any{"app": "web"},
				"ports":    []any{map[string]any{"name": "http", "port": int64(80), "targetPort": int64(echoPort), "protocol": "TCP"}},
			}),
			Modalities: canary,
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
		Modalities: canary,
	}
}

func route(ns, name string, target map[string]any) apply.Desired {
	return apply.Desired{Object: object(gvkIngressRoute, ns, name, map[string]any{
		"entryPoints": []any{"websecure"},
		"routes": []any{map[string]any{
			"match":    "Host(`" + host(ns) + "`)",
			"kind":     "Rule",
			"services": []any{target},
		}},
		"tls": map[string]any{},
	})}
}

// withPriority sets the priority of the route's only rule.
func withPriority(d apply.Desired, priority int64) apply.Desired {
	routes := d.Object.Object["spec"].(map[string]any)["routes"].([]any)
	routes[0].(map[string]any)["priority"] = priority
	return d
}

// weightedRoute sends the host to the weighted TraefikService, at a priority above the stable
// route's, so it serves whenever the TraefikService exists.
func (s server) weightedRoute() apply.Desired {
	return withMarker(withPriority(route(s.ns, "web", map[string]any{"name": "web", "kind": "TraefikService"}), 100), "route-weighted")
}

// stableRoute sends the same host straight to the stable Service, at a lower priority. While
// the TraefikService exists, it never matches first; when the TraefikService is gone, Traefik
// drops the weighted router and this one serves alone, so the stable path never depends on
// the weighted object.
func (s server) stableRoute() apply.Desired {
	return withMarker(withPriority(route(s.ns, "web-stable", map[string]any{"name": "web-stable", "port": int64(80)}), 1), "route-stable")
}

// withMarker adds the middleware that names the router on every answer it serves.
func withMarker(d apply.Desired, middleware string) apply.Desired {
	routes := d.Object.Object["spec"].(map[string]any)["routes"].([]any)
	routes[0].(map[string]any)["middlewares"] = []any{map[string]any{"name": middleware}}
	return d
}

// routeMarker is the middleware that sets X-Route on the answers of one router.
func routeMarker(ns, name, via string) apply.Desired {
	return apply.Desired{Object: object(gvkMiddleware, ns, name, map[string]any{
		"headers": map[string]any{"customResponseHeaders": map[string]any{"X-Route": via}},
	})}
}

func podTemplate(app, text string, listen, ready int64) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"app": app}},
		"spec": map[string]any{
			"terminationGracePeriodSeconds": int64(15),
			"containers": []any{map[string]any{
				"name":  "echo",
				"image": echoImage,
				"args":  []any{"-text=" + text, fmt.Sprintf("-listen=:%d", listen)},
				"ports": []any{map[string]any{"containerPort": listen, "name": "http"}},
				"readinessProbe": map[string]any{
					"httpGet":       map[string]any{"path": "/", "port": ready},
					"periodSeconds": int64(1),
				},
				// Traefik drops an endpoint a moment after the pod stops being ready; the pod
				// keeps serving meanwhile (Kubernetes 1.34 sleep action, no binary needed).
				"lifecycle": map[string]any{"preStop": map[string]any{"sleep": map[string]any{"seconds": int64(8)}}},
				"resources": map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}},
			}},
		},
	}
}

func (s server) rollout() apply.Desired {
	steps := s.steps
	if steps == nil {
		steps = []any{
			map[string]any{"setWeight": int64(20)},
			map[string]any{"pause": map[string]any{}},
			map[string]any{"setWeight": int64(50)},
			map[string]any{"pause": map[string]any{}},
		}
	}
	ready := int64(echoPort)
	if s.readyPort != 0 {
		ready = s.readyPort
	}
	spec := map[string]any{
		"revisionHistoryLimit": int64(3),
		"selector":             map[string]any{"matchLabels": map[string]any{"app": "web"}},
		"template":             podTemplate("web", s.text, echoPort, ready),
		"strategy": map[string]any{"canary": map[string]any{
			"stableService":         "web-stable",
			"canaryService":         "web-canary",
			"scaleDownDelaySeconds": int64(30),
			"trafficRouting":        map[string]any{"traefik": map[string]any{"weightedTraefikServiceName": "web"}},
			"steps":                 steps,
		}},
	}
	if s.progressDeadline > 0 {
		spec["progressDeadlineSeconds"] = s.progressDeadline
		spec["progressDeadlineAbort"] = true
	}
	modalities := autoscale
	if s.replicas > 0 {
		spec["replicas"] = s.replicas
		modalities = manual
	}
	return apply.Desired{Object: object(gvkRollout, s.ns, "web", spec), Modalities: modalities}
}

// desired returns the server in dependency order.
func (s server) desired() []apply.Desired {
	out := []apply.Desired{middleware(s.ns, "web-headers", s.text), routeMarker(s.ns, "route-stable", "stable"),
		routeMarker(s.ns, "route-weighted", "weighted")}
	out = append(out, s.services()...)
	out = append(out, s.weighted(), s.rollout(), s.stableRoute(), s.weightedRoute())
	return out
}

// middleware is a child with no field another controller owns, whose content a release
// changes.
func middleware(ns, name, value string) apply.Desired {
	return apply.Desired{Object: object(gvkMiddleware, ns, name, map[string]any{
		"headers": map[string]any{"customRequestHeaders": map[string]any{"X-Release": value}},
	})}
}

func worker(ns, name, text string) apply.Desired {
	return apply.Desired{Object: object(gvkDeployment, ns, name, map[string]any{
		"replicas": int64(1),
		"selector": map[string]any{"matchLabels": map[string]any{"app": name}},
		"template": podTemplate(name, text, echoPort, echoPort),
	}), Modalities: manual}
}

// drain resolves the journal and returns the operations that stay open.
func (e *env) drain(t *testing.T) []apply.OpenOperation {
	t.Helper()
	open, err := e.applier.Resolve(context.Background())
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	return open
}

// traffic sends requests through Traefik and counts the answers.
type traffic struct {
	host string
	mu   sync.Mutex
	// answers counts the answers by body; routes counts them by the router that served
	// them (the X-Route header its middleware adds).
	answers  map[string]int
	routes   map[string]int
	failures int
	first    string
	// allFailures and firstEver count every failure since the start; reset leaves them.
	allFailures int
	firstEver   string
	// log holds every request's end, in order, for the windows a test cuts afterwards.
	log  []trafficEvent
	stop context.CancelFunc
	done chan struct{}
}

func startTraffic(t *testing.T, host string) *traffic {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tr := &traffic{host: host, answers: map[string]int{}, routes: map[string]int{}, stop: cancel, done: make(chan struct{})}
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
			text := strings.TrimSpace(string(body))
			if !knownVersions[text] {
				tr.fail(fmt.Sprintf("answer %q is no version a test deploys", text))
				continue
			}
			via := resp.Header.Get("X-Route")
			if via != "stable" && via != "weighted" {
				tr.fail(fmt.Sprintf("answer %q came through an unknown router %q", text, via))
				continue
			}
			tr.mu.Lock()
			tr.answers[text]++
			tr.routes[via]++
			tr.log = append(tr.log, trafficEvent{at: time.Now(), ok: true, text: text})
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
	tr.log = append(tr.log, trafficEvent{at: time.Now(), detail: msg})
	if tr.firstEver == "" {
		tr.firstEver = time.Now().UTC().Format(time.RFC3339Nano) + " " + msg
	}
	if tr.first == "" {
		tr.first = time.Now().UTC().Format(time.RFC3339Nano) + " " + msg
	}
}

type trafficEvent struct {
	at     time.Time
	ok     bool
	text   string
	detail string
}

// since returns the requests that ended after t, in order.
func (tr *traffic) since(t time.Time) []trafficEvent {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []trafficEvent
	for _, ev := range tr.log {
		if ev.at.After(t) {
			out = append(out, ev)
		}
	}
	return out
}

func (tr *traffic) Stop() {
	tr.stop()
	<-tr.done
}

// knownVersions are the bodies the test servers answer with. Any other answer fails.
var knownVersions = map[string]bool{"v1": true, "v2": true, "old": true, "new": true}

// window counts the answers of the next n successful requests, with the failures among them.
type window struct {
	answers  map[string]int
	routes   map[string]int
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
	w := window{answers: map[string]int{}, routes: map[string]int{}, failures: tr.failures, first: tr.first}
	for k, v := range tr.answers {
		w.answers[k] = v
	}
	for k, v := range tr.routes {
		w.routes[k] = v
	}
	return w
}

// reset zeroes the counters and returns what they held.
func (tr *traffic) reset() window {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	w := window{answers: tr.answers, routes: tr.routes, failures: tr.failures, first: tr.first}
	tr.answers, tr.routes, tr.failures, tr.first = map[string]int{}, map[string]int{}, 0, ""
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

// auditLog reads the API server audit log. The kind source greps the log file on the node;
// another cluster plugs its source (CloudWatch Logs for EKS) in behind searchAudit, which
// returns the raw lines holding a string. An empty answer is read as "no event yet", never as
// "no request".
type auditLog struct{}

// searchAudit returns the audit log lines that contain needle.
func searchAudit(ctx context.Context, needle string) ([][]byte, error) {
	out, err := exec.CommandContext(ctx, "docker", "exec", kindNode, "grep", "-F", "--", needle, "/var/log/kubernetes/audit/audit.log").Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // grep found nothing
	}
	if err != nil {
		return nil, fmt.Errorf("search the audit log: %w", err)
	}
	return bytes.Split(bytes.TrimSpace(out), []byte("\n")), nil
}

// rawAuditEvent is the part of an audit.k8s.io/v1 Event the tests read.
type rawAuditEvent struct {
	AuditID string `json:"auditID"`
	Stage   string `json:"stage"`
	Verb    string `json:"verb"`
	User    struct {
		Username string `json:"username"`
	} `json:"user"`
	ObjectRef struct {
		APIGroup    string `json:"apiGroup"`
		Resource    string `json:"resource"`
		Subresource string `json:"subresource"`
		Namespace   string `json:"namespace"`
		Name        string `json:"name"`
	} `json:"objectRef"`
	ResponseStatus struct {
		Code int `json:"code"`
	} `json:"responseStatus"`
	ResponseObject struct {
		Metadata struct {
			UID types.UID `json:"uid"`
		} `json:"metadata"`
	} `json:"responseObject"`
	Annotations map[string]string `json:"annotations"`
}

func (auditLog) Events(ctx context.Context, auditID string) ([]apply.AuditEvent, error) {
	lines, err := searchAudit(ctx, auditID)
	if err != nil {
		return nil, err
	}
	var events []apply.AuditEvent
	for _, line := range lines {
		var ev rawAuditEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, fmt.Errorf("audit line: %w", err)
		}
		if ev.AuditID != auditID {
			continue
		}
		events = append(events, apply.AuditEvent{
			AuditID: ev.AuditID, Stage: ev.Stage, Verb: ev.Verb, APIGroup: ev.ObjectRef.APIGroup,
			Resource: ev.ObjectRef.Resource, Subresource: ev.ObjectRef.Subresource,
			Namespace: ev.ObjectRef.Namespace, Name: ev.ObjectRef.Name, Code: ev.ResponseStatus.Code,
			ObjectUID: ev.ResponseObject.Metadata.UID, User: ev.User.Username, Annotations: ev.Annotations,
		})
	}
	return events, nil
}

// auditedWrites returns, from the API server audit log, every completed UPDATE or PATCH of
// one object (its subresources included) by a user whose name contains who, as
// "verb resource/subresource by user". The policy logs every write, so an empty answer is
// evidence that no such write reached the API server.
func auditedWrites(t *testing.T, ns, resource, name, who string) []string {
	t.Helper()
	lines, err := searchAudit(context.Background(), `"namespace":"`+ns+`"`)
	if err != nil {
		t.Fatal(err)
	}
	var writes []string
	for _, line := range lines {
		var ev rawAuditEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("audit line: %v", err)
		}
		if ev.Stage != "ResponseComplete" || (ev.Verb != "update" && ev.Verb != "patch") || ev.ObjectRef.Namespace != ns ||
			ev.ObjectRef.Resource != resource || ev.ObjectRef.Name != name || !strings.Contains(ev.User.Username, who) {
			continue
		}
		writes = append(writes, fmt.Sprintf("%s %s/%s by %s", ev.Verb, ev.ObjectRef.Resource, ev.ObjectRef.Subresource, ev.User.Username))
	}
	return writes
}

// neverSent reports whether o is the operation whose request the injected fault kept from
// being sent: the process died right after the journal stored its Begin, or right before the
// request itself. Nothing can prove such a request will never arrive. A CREATE stays open
// (plan section 4.3); a conditional write stays open until its object changes, which no later
// write may do when the object already holds what it asks. Every other operation must find
// evidence of its end.
func neverSent(o apply.OpenOperation, injected string, sent bool) bool {
	target := fmt.Sprintf("%s %s/%s", o.Kind, o.Ref.GVK.Kind, o.Ref.Name)
	return (injected == "journal begin "+target && sent) || (injected == target && !sent)
}
