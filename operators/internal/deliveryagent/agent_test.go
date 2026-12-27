// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

const (
	cellID        = "cell-0"
	deliveryLabel = "runtime.getloopscale.com/delivery-namespace"
)

// One API server for the package: each test registers its own environment.
var (
	cell  *celltest.Cell
	agent client.Client
	// registry acts as the cell's registry writer, the only writer of the namespaces,
	// registrations and parameters of delivery.
	registry client.Client
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	t := &mainT{}
	defer t.cleanup()
	cell = celltest.Start(t)
	agent = cell.As(t, celltest.ServiceAccount(celltest.AgentSA))
	registry = cell.As(t, celltest.ServiceAccount(celltest.RegistrySA))
	if t.failed {
		return 1
	}
	return m.Run()
}

// mainT lets TestMain start the shared API server with the helpers tests use.
type mainT struct {
	testing.TB
	failed   bool
	cleanups []func()
}

func (t *mainT) Helper() {}
func (t *mainT) Logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
func (t *mainT) Cleanup(f func()) { t.cleanups = append(t.cleanups, f) }
func (t *mainT) Errorf(format string, args ...any) {
	t.failed = true
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}
func (t *mainT) Fatal(args ...any) { t.Fatalf("%s", fmt.Sprint(args...)) }
func (t *mainT) Fatalf(format string, args ...any) {
	t.cleanup()
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
func (t *mainT) cleanup() {
	for i := len(t.cleanups) - 1; i >= 0; i-- {
		t.cleanups[i]()
	}
	t.cleanups = nil
}

var envCounter atomic.Int64

func uuidFor(kind byte, n int64) string {
	return fmt.Sprintf("%02x000000-0000-4000-8000-%012x", kind, n)
}

// env is one registered environment of the cell: its App namespace, the parameter the
// admission policy reads, and its registration.
type env struct {
	id        loopruntimev1.EnvironmentIdentity
	namespace string
	reg       *loopruntimev1.EnvironmentRegistration
}

// namespaceLabels are the labels the cell's admission wants on a delivery namespace.
func (e *env) namespaceLabels() map[string]string {
	return map[string]string{
		deliveryLabel: "true", "runtime.getloopscale.com/environment": e.id.EnvironmentUID,
		"runtime.getloopscale.com/tenant": e.id.TenantID, "policy.sigstore.dev/include": "true",
	}
}

func newEnv(t *testing.T, epoch int64) *env {
	t.Helper()
	n := envCounter.Add(1)
	e := &env{
		id:        loopruntimev1.EnvironmentIdentity{TenantID: fmt.Sprintf("tn-agent-%d", n), ProjectID: fmt.Sprintf("proj-agent-%d", n), EnvironmentUID: uuidFor(0x0c, n)},
		namespace: fmt.Sprintf("agent-env-%d", n),
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.namespace, Labels: e.namespaceLabels()}}
	mustCreate(t, ns)
	e.setParameter(t, string(ns.UID), epoch)
	e.reg = &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: e.namespace, Namespace: celltest.PlatformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: e.id, CellID: cellID, Epoch: epoch,
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: e.namespace, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}},
			ExecutionProfile: testProfile, Limits: testLimits,
		},
	}
	// The registration stays when the test ends: the cell's admission lets only the
	// namespace controller delete one, while the platform namespace goes away.
	mustCreate(t, e.reg)
	e.awaitAdmission(t, epoch)
	return e
}

// namespaceController is the namespace controller's user, the one identity the cell's
// admission lets delete a release, and only in a namespace being deleted.
const namespaceController = "system:serviceaccount:kube-system:namespace-controller"

// recreateNamespace deletes the environment's namespace the way a cluster does and creates
// it again under the same name: the namespace controller deletes the release once the
// namespace is being deleted, the namespace is finalized, and the registration and the
// parameter then authorize the new namespace's UID. envtest runs no namespace controller,
// so the test acts as one.
func (e *env) recreateNamespace(t *testing.T, epoch int64) {
	t.Helper()
	e.removeNamespace(t)
	again := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.namespace, Labels: e.namespaceLabels()}}
	mustCreate(t, again)
	updateRegistration(t, e, func(s *loopruntimev1.EnvironmentRegistrationSpec) { s.Namespaces[0].UID = string(again.UID) })
	e.setParameter(t, string(again.UID), epoch)
	e.awaitAdmission(t, epoch)
}

// removeNamespace deletes the environment's namespace the way a cluster does, acting as the
// namespace controller, and waits until it is gone.
func (e *env) removeNamespace(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	ns := &corev1.Namespace{}
	if err := cell.Admin.Get(ctx, client.ObjectKey{Name: e.namespace}, ns); err != nil {
		t.Fatal(err)
	}
	if err := cell.Admin.Delete(ctx, ns); err != nil {
		t.Fatalf("delete namespace %s: %v", e.namespace, err)
	}
	nc := cell.As(t, namespaceController)
	rel := &loopruntimev1.EnvironmentRelease{ObjectMeta: metav1.ObjectMeta{Namespace: e.namespace, Name: deliveryagent.ReleaseName}}
	// The policy reads the namespace from the API server's informer, which sees the
	// deletion a moment after it is written.
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := nc.Delete(ctx, rel)
		if err == nil || apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(deadline) || !strings.Contains(err.Error(), "in a namespace that is not being deleted") {
			t.Fatalf("the namespace controller deletes the release of %s: %v", e.namespace, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := cell.Admin.DeleteAllOf(ctx, &loopruntimev1.CellEnvironment{}, client.InNamespace(e.namespace)); err != nil {
		t.Fatalf("empty namespace %s: %v", e.namespace, err)
	}
	if err := cell.Admin.Get(ctx, client.ObjectKey{Name: e.namespace}, ns); err != nil {
		t.Fatal(err)
	}
	ns.Spec.Finalizers = nil
	clientset, err := kubernetes.NewForConfig(cell.Config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().Namespaces().Finalize(ctx, ns, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("finalize namespace %s: %v", e.namespace, err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		err := cell.Admin.Get(ctx, client.ObjectKey{Name: e.namespace}, &corev1.Namespace{})
		if apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("namespace %s still present after it was finalized: %v", e.namespace, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

var (
	testProfile = loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-pro"}
	testLimits  = loopruntimev1.EnvironmentLimits{
		MaxReplicas: 5, ContainerCPU: resource.MustParse("1"), ContainerMemory: resource.MustParse("1Gi"),
		ContainerEphemeralStorage: resource.MustParse("1Gi"),
	}
)

func (e *env) setParameter(t *testing.T, nsUID string, epoch int64) {
	t.Helper()
	ctx := context.Background()
	p := &loopruntimev1.CellEnvironment{}
	key := client.ObjectKey{Namespace: e.namespace, Name: loopruntimev1.CellEnvironmentParameterName}
	err := cell.Admin.Get(ctx, key, p)
	switch {
	case apierrors.IsNotFound(err):
		p = &loopruntimev1.CellEnvironment{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: loopruntimev1.CellEnvironmentSpec{
				Identity: e.id, CellID: cellID, Epoch: epoch, NamespaceUID: nsUID, Role: loopruntimev1.NamespaceRoleApp,
				ExecutionProfile: testProfile, Limits: testLimits,
			},
		}
		mustCreate(t, p)
	case err != nil:
		t.Fatal(err)
	default:
		p.Spec.Epoch = epoch
		if err := registry.Update(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
}

// awaitAdmission returns once the admission policy holds the namespace to its parameter
// at epoch: a dry-run release of the environment at that epoch is allowed and one at the
// next epoch is refused. The policy and its parameters reach the admission plugin through
// informers, so what was written a moment ago may not be enforced yet.
func (e *env) awaitAdmission(t *testing.T, epoch int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	probe := func(epoch int64) error {
		return agent.Create(context.Background(), &loopruntimev1.EnvironmentRelease{
			ObjectMeta: metav1.ObjectMeta{Name: "admission-probe", Namespace: e.namespace},
			Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: e.id, Epoch: epoch, Revision: 1, Snapshot: []byte("probe")},
		}, client.DryRunAll)
	}
	for {
		allowed, refused := probe(epoch), probe(epoch+1)
		if allowed == nil && apierrors.IsForbidden(refused) && strings.Contains(refused.Error(), "but the cell authorizes epoch") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("admission in %s does not hold epoch %d: allowed %v, refused %v", e.namespace, epoch, allowed, refused)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// awaitParameterGone returns once the admission policy no longer finds the namespace's
// parameter: a dry-run release is refused as a missing parameter.
func (e *env) awaitParameterGone(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := agent.Create(context.Background(), &loopruntimev1.EnvironmentRelease{
			ObjectMeta: metav1.ObjectMeta{Name: "admission-probe", Namespace: e.namespace},
			Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: e.id, Epoch: 1, Revision: 1, Snapshot: []byte("probe")},
		}, client.DryRunAll)
		if apierrors.IsInvalid(err) && strings.Contains(err.Error(), "no params found for policy binding") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("admission in %s still finds a parameter: %v", e.namespace, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// mustCreate creates an object of the registry as the registry writer.
func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := registry.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

var commandCounter atomic.Int64

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// canonicalDigest is the digest of a release's snapshot as the API computes it: of the
// canonical bytes, which a release holds as they are or in gzip, named by the gzip magic.
// It decodes with the standard library alone, apart from the code under test.
func canonicalDigest(t *testing.T, held []byte) string {
	t.Helper()
	if !bytes.HasPrefix(held, []byte{0x1f, 0x8b}) {
		return digest(held)
	}
	r, err := gzip.NewReader(bytes.NewReader(held))
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return digest(canonical)
}

func (e *env) command(epoch, revision int64, snapshot string) cellapi.Command {
	n := commandCounter.Add(1)
	return cellapi.Command{
		ID: uuidFor(0x1d, n), ClaimID: uuidFor(0x1c, n), TenantID: e.id.TenantID, EnvironmentUID: e.id.EnvironmentUID,
		PlacementEpoch: epoch, Revision: revision, Kind: cellapi.CommandApply, OperationKind: "deploy",
		OperationID: uuidFor(0x10, n), SnapshotDigest: digest([]byte(snapshot)), Snapshot: []byte(snapshot),
		RestoreGeneration: 1,
	}
}

// release reads the environment's release as the admin sees it, or nil.
func (e *env) release(t *testing.T) *loopruntimev1.EnvironmentRelease {
	t.Helper()
	r := &loopruntimev1.EnvironmentRelease{}
	err := cell.Admin.Get(context.Background(), client.ObjectKey{Namespace: e.namespace, Name: deliveryagent.ReleaseName}, r)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// admit records the spec's revision as the intent, as the cell operator does once it holds
// no other candidate.
func (e *env) admit(t *testing.T) {
	t.Helper()
	operator := cell.As(t, celltest.ServiceAccount(celltest.OperatorSA))
	r := e.release(t)
	r.Status.Intent = &loopruntimev1.ReleaseIntent{Epoch: r.Spec.Epoch, Revision: r.Spec.Revision, Generation: r.Generation, SnapshotDigest: digest(r.Spec.Snapshot)}
	r.Status.ObservedRevision = r.Spec.Revision
	if err := operator.Status().Update(context.Background(), r); err != nil {
		t.Fatalf("admit the release's revision: %v", err)
	}
}

// call is one reply the gateway double received.
type call struct {
	route string
	id    string
	ack   cellapi.Acknowledgement
	def   cellapi.Deferral
	fail  cellapi.Failure
	// retired is the body of a confirmed retirement.
	retired cellapi.Retirement
}

// gateway is a double of the API's cell gateway: each claim hands out the next batch, and
// each reply is answered with the next scripted error, or nil.
type gateway struct {
	mu       sync.Mutex
	batches  [][]cellapi.Command
	claimErr error
	answers  []error
	calls    []call
	// outcomes is the outcome answered for each environment's candidate, and superseded for
	// any other: the API ended every revision a newer command replaces. candidates records
	// every candidate asked about.
	outcomes   map[string]string
	candidates []cellapi.CandidateRef
}

func (g *gateway) StatusVersions(_ context.Context, uids []string, candidates []cellapi.CandidateRef) ([]int64, []cellapi.CandidateOutcome, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.candidates = append(g.candidates, candidates...)
	outcomes := make([]cellapi.CandidateOutcome, len(uids))
	for i, uid := range uids {
		outcomes[i] = cellapi.CandidateOutcome{Outcome: cellapi.CandidateSuperseded}
		if o, ok := g.outcomes[uid]; ok {
			outcomes[i].Outcome = o
		}
	}
	return make([]int64, len(uids)), outcomes, nil
}

func (g *gateway) Claim(context.Context, int32) ([]cellapi.Command, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.claimErr != nil {
		return nil, g.claimErr
	}
	if len(g.batches) == 0 {
		return nil, nil
	}
	b := g.batches[0]
	g.batches = g.batches[1:]
	return b, nil
}

func (g *gateway) answer(c call) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, c)
	if len(g.answers) == 0 {
		return nil
	}
	err := g.answers[0]
	g.answers = g.answers[1:]
	return err
}

func (g *gateway) Acknowledge(_ context.Context, id string, a cellapi.Acknowledgement) error {
	return g.answer(call{route: "acknowledge", id: id, ack: a})
}

func (g *gateway) Defer(_ context.Context, id string, d cellapi.Deferral) error {
	return g.answer(call{route: "defer", id: id, def: d})
}

func (g *gateway) Fail(_ context.Context, id string, f cellapi.Failure) error {
	return g.answer(call{route: "fail", id: id, fail: f})
}

func (g *gateway) replies() []call {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]call(nil), g.calls...)
}

// writer forwards the agent's creates and applies, with hooks before and after each.
type writer struct {
	client.Client
	before func()
	after  func(error) error
}

func (w *writer) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if w.before != nil {
		w.before()
	}
	err := w.Client.Create(ctx, obj, opts...)
	if w.after != nil {
		return w.after(err)
	}
	return err
}

func (w *writer) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
	if w.before != nil {
		w.before()
	}
	err := w.Client.Apply(ctx, obj, opts...)
	if w.after != nil {
		return w.after(err)
	}
	return err
}

func newAgent(t *testing.T, g *gateway, mutate func(*deliveryagent.Config)) *deliveryagent.Agent {
	t.Helper()
	cfg := deliveryagent.Config{
		CellID: cellID, PlatformNamespace: celltest.PlatformNamespace, Gateway: g, Reader: agent, Writer: agent, StatusWriter: agent.Status(),
		Batch: 4, PollInterval: time.Second, MaxBackoff: time.Minute, ReplyAttempts: 3,
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Log:   logr.Discard(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	a, err := deliveryagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func roundOn(t *testing.T, a *deliveryagent.Agent, g *gateway, cmds ...cellapi.Command) []call {
	t.Helper()
	if g == nil {
		t.Fatal("roundOn needs the agent's gateway")
	}
	before := len(g.replies())
	g.mu.Lock()
	g.batches = append(g.batches, cmds)
	g.mu.Unlock()
	if n, err := a.Round(context.Background()); err != nil || n != len(cmds) {
		t.Fatalf("Round = %d, %v, want %d commands", n, err, len(cmds))
	}
	return g.replies()[before:]
}

// wantAck checks that the only reply acknowledges cmd with the release the cell holds.
func wantAck(t *testing.T, e *env, cmd cellapi.Command, got []call) cellapi.Acknowledgement {
	t.Helper()
	r := e.release(t)
	if len(got) != 1 || got[0].route != "acknowledge" || got[0].id != cmd.ID || r == nil {
		t.Fatalf("replies %+v with release %v, want one acknowledgement of %s", got, r, cmd.ID)
	}
	want := cellapi.Acknowledgement{
		ClaimID: cmd.ClaimID, ResourceUID: string(r.UID), Generation: r.Generation, SnapshotDigest: canonicalDigest(t, r.Spec.Snapshot),
	}
	if got[0].ack != want {
		t.Fatalf("acknowledgement %+v, want %+v", got[0].ack, want)
	}
	return got[0].ack
}

func wantReply(t *testing.T, got []call, route string, cmd cellapi.Command, reason string) call {
	t.Helper()
	if len(got) != 1 || got[0].route != route || got[0].id != cmd.ID {
		t.Fatalf("replies %+v, want one %s of %s", got, route, cmd.ID)
	}
	r := got[0].def.Reason + got[0].fail.Reason
	if !strings.Contains(r, reason) {
		t.Fatalf("%s reason %q, want it to mention %q", route, r, reason)
	}
	if claim := got[0].def.ClaimID + got[0].fail.ClaimID; claim != cmd.ClaimID {
		t.Fatalf("%s under claim %q, want %q", route, claim, cmd.ClaimID)
	}
	return got[0]
}

func wantDeferral(t *testing.T, got []call, cmd cellapi.Command, after time.Duration, reason string) {
	t.Helper()
	c := wantReply(t, got, "defer", cmd, reason)
	if c.def.RetryAfterSeconds != int64(after/time.Second) {
		t.Fatalf("deferred for %ds, want %s", c.def.RetryAfterSeconds, after)
	}
}

var errLost = fmt.Errorf("%w: the answer was lost", cellapi.ErrUnavailable)

// The cell helpers log through the TB they get (celltest.AwaitBindings does when the authorizer
// takes over a second); mainT, which embeds a nil testing.TB, must not panic there.
func TestMainTLogsWithoutPanicking(t *testing.T) {
	(&mainT{}).Logf("the authorizer answered after %s", "2s")
}
