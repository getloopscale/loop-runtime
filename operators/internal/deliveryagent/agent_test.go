// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
)

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	t := &mainT{}
	defer t.cleanup()
	cell = celltest.Start(t)
	agent = cell.As(t, celltest.ServiceAccount(celltest.AgentSA))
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

func newEnv(t *testing.T, epoch int64) *env {
	t.Helper()
	n := envCounter.Add(1)
	e := &env{
		id:        loopruntimev1.EnvironmentIdentity{TenantUID: uuidFor(0x0a, n), ProjectUID: uuidFor(0x0b, n), EnvironmentUID: uuidFor(0x0c, n)},
		namespace: fmt.Sprintf("agent-env-%d", n),
	}
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e.namespace, Labels: map[string]string{deliveryLabel: "true"}}}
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
	mustCreate(t, e.reg)
	t.Cleanup(func() {
		_ = cell.Admin.Delete(ctx, e.reg)
	})
	e.awaitAdmission(t, epoch)
	return e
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
		if err := cell.Admin.Update(ctx, p); err != nil {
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

func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := cell.Admin.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

var commandCounter atomic.Int64

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (e *env) command(epoch, revision int64, snapshot string) cellapi.Command {
	n := commandCounter.Add(1)
	return cellapi.Command{
		ID: uuidFor(0x1d, n), ClaimID: uuidFor(0x1c, n), TenantID: e.id.TenantUID, EnvironmentUID: e.id.EnvironmentUID,
		PlacementEpoch: epoch, Revision: revision, Kind: cellapi.CommandApply, OperationKind: "deploy",
		OperationID: uuidFor(0x10, n), SnapshotDigest: digest([]byte(snapshot)), Snapshot: []byte(snapshot),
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

// call is one reply the gateway double received.
type call struct {
	route string
	id    string
	ack   cellapi.Acknowledgement
	def   cellapi.Deferral
	fail  cellapi.Failure
}

// gateway is a double of the API's cell gateway: each claim hands out the next batch, each
// reply is answered with the next scripted error, or nil, and so is each status, from the
// script of its environment.
type gateway struct {
	mu            sync.Mutex
	batches       [][]cellapi.Command
	claimErr      error
	answers       []error
	calls         []call
	statusAnswers map[string][]error
	statusesSent  []cellapi.Status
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

func (g *gateway) ReportStatus(_ context.Context, st cellapi.Status) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.statusesSent = append(g.statusesSent, st)
	script := g.statusAnswers[st.EnvironmentUID]
	if len(script) == 0 {
		return nil
	}
	g.statusAnswers[st.EnvironmentUID] = script[1:]
	return script[0]
}

// statusesOf is every status the gateway double received for the environment, in order.
func (g *gateway) statusesOf(e *env) []cellapi.Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []cellapi.Status
	for _, st := range g.statusesSent {
		if st.EnvironmentUID == e.id.EnvironmentUID {
			out = append(out, st)
		}
	}
	return out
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
		CellID: cellID, PlatformNamespace: celltest.PlatformNamespace, Gateway: g, Reader: agent, Writer: agent,
		Batch: 4, PollInterval: time.Second, MaxBackoff: time.Minute, ReplyAttempts: 3, StatusInterval: time.Second,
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

// statusRecord reads the environment's status record as the admin sees it, or nil.
func (e *env) statusRecord(t *testing.T) *loopruntimev1.EnvironmentStatusRecord {
	t.Helper()
	r := &loopruntimev1.EnvironmentStatusRecord{}
	err := cell.Admin.Get(context.Background(), client.ObjectKey{Namespace: celltest.PlatformNamespace, Name: e.id.EnvironmentUID}, r)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// wantAck checks that the only reply acknowledges cmd with the release and the status
// record the cell holds.
func wantAck(t *testing.T, e *env, cmd cellapi.Command, got []call) cellapi.Acknowledgement {
	t.Helper()
	r, rec := e.release(t), e.statusRecord(t)
	if len(got) != 1 || got[0].route != "acknowledge" || got[0].id != cmd.ID || r == nil || rec == nil {
		t.Fatalf("replies %+v with release %v and record %v, want one acknowledgement of %s", got, r, rec, cmd.ID)
	}
	want := cellapi.Acknowledgement{
		ClaimID: cmd.ClaimID, ResourceUID: string(r.UID), Generation: r.Generation, SnapshotDigest: digest(r.Spec.Snapshot),
		RecordUID: string(rec.UID),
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
