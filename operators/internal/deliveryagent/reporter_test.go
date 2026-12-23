// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// statusGateway is a double of the cell gateway's status routes: it hands out the version
// set for each environment (0 for any other) and records every request.
type statusGateway struct {
	mu sync.Mutex
	// versions is the version of each environment; next replaces it after each request.
	versions map[string]int64
	next     []map[string]int64
	// onVersions runs after the versions were taken, before they are answered.
	onVersions  func()
	versionsErr error
	reportErr   map[string]error
	asked       [][]string
	reports     []cellapi.Status
}

func (g *statusGateway) StatusVersions(_ context.Context, uids []string) ([]int64, error) {
	g.mu.Lock()
	g.asked = append(g.asked, append([]string(nil), uids...))
	if g.versionsErr != nil {
		g.mu.Unlock()
		return nil, g.versionsErr
	}
	out := make([]int64, len(uids))
	for i, uid := range uids {
		out[i] = g.versions[uid]
	}
	if len(g.next) > 0 {
		g.versions, g.next = g.next[0], g.next[1:]
	}
	hook := g.onVersions
	g.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, nil
}

func (g *statusGateway) ReportStatus(_ context.Context, s cellapi.Status) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reports = append(g.reports, s)
	return true, g.reportErr[s.EnvironmentUID]
}

// reportsOf returns the reports of one environment, in the order sent.
func (g *statusGateway) reportsOf(uid string) []cellapi.Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []cellapi.Status
	for _, s := range g.reports {
		if s.EnvironmentUID == uid {
			out = append(out, s)
		}
	}
	return out
}

func newReporter(t *testing.T, g *statusGateway, mutate func(*deliveryagent.ReporterConfig)) *deliveryagent.Reporter {
	t.Helper()
	cfg := deliveryagent.ReporterConfig{
		CellID: cellID, PlatformNamespace: celltest.PlatformNamespace, Gateway: g, Reader: agent,
		ReadTimeout: 30 * time.Second, Interval: time.Second, MaxBackoff: time.Minute,
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Log:   logr.Discard(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	r, err := deliveryagent.NewReporter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func report(t *testing.T, r *deliveryagent.Reporter) {
	t.Helper()
	if _, err := r.Report(context.Background()); err != nil {
		t.Fatalf("Report = %v", err)
	}
}

// delivered registers an environment and delivers revision 1 of it, as the agent does.
func delivered(t *testing.T, snapshot string) *env {
	t.Helper()
	e := newEnv(t, 1)
	g := &gateway{}
	cmd := e.command(1, 1, snapshot)
	wantAck(t, e, cmd, roundOn(t, newAgent(t, g, nil), g, cmd))
	return e
}

// setConditions writes the release's conditions as the cell operator does.
func (e *env) setConditions(t *testing.T, conds ...metav1.Condition) {
	t.Helper()
	operator := cell.As(t, celltest.ServiceAccount(celltest.OperatorSA))
	r := e.release(t)
	for i := range conds {
		conds[i].LastTransitionTime = metav1.Now()
		if conds[i].Reason == "" {
			conds[i].Reason = "Test"
		}
	}
	r.Status.Conditions = conds
	if err := operator.Status().Update(context.Background(), r); err != nil {
		t.Fatalf("update the release's status: %v", err)
	}
}

func ready(status metav1.ConditionStatus, observedGeneration int64) metav1.Condition {
	return metav1.Condition{Type: loopruntimev1.TypeReady, Status: status, ObservedGeneration: observedGeneration}
}

func onlyReport(t *testing.T, g *statusGateway, uid string) cellapi.Status {
	t.Helper()
	got := g.reportsOf(uid)
	if len(got) != 1 {
		t.Fatalf("reports of %s: %+v, want one", uid, got)
	}
	return got[0]
}

// The report is the release as the API server holds it, with the version got for it.
func TestReporterReportsTheReleaseAtTheVersionItGot(t *testing.T) {
	e := delivered(t, "snapshot one")
	r := e.release(t)
	e.setConditions(t, ready(metav1.ConditionTrue, r.Generation))
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 5}}
	report(t, newReporter(t, g, nil))
	want := cellapi.Status{
		EnvironmentUID: e.id.EnvironmentUID, Version: 5, ResourceUID: string(r.UID), PlacementEpoch: 1, Revision: 1,
		Generation: r.Generation, ObservedGeneration: r.Generation, Ready: true, SnapshotDigest: digest([]byte("snapshot one")),
	}
	if got := onlyReport(t, g, e.id.EnvironmentUID); got != want {
		t.Fatalf("report %+v, want %+v", got, want)
	}
}

// CheckReadAfter: the release is read after the version is handed out. A change made
// between the version's answer and the read is in the report.
func TestReporterReadsTheReleaseAfterItGetsTheVersion(t *testing.T) {
	e := delivered(t, "read after")
	gen := e.release(t).Generation
	e.setConditions(t, ready(metav1.ConditionFalse, gen))
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 3}}
	g.onVersions = func() { e.setConditions(t, ready(metav1.ConditionTrue, gen)) }
	report(t, newReporter(t, g, nil))
	if got := onlyReport(t, g, e.id.EnvironmentUID); !got.Ready {
		t.Fatalf("report %+v, want the release as read after the version: ready", got)
	}
}

// CheckResend, and no version kept from an earlier report: every report gets the
// versions again and sends every observation again, changed or not.
func TestReporterSendsEveryObservationAgainAtTheVersionItGetsAgain(t *testing.T) {
	e := delivered(t, "again")
	e.setConditions(t, ready(metav1.ConditionTrue, e.release(t).Generation))
	uid := e.id.EnvironmentUID
	g := &statusGateway{versions: map[string]int64{uid: 4}, next: []map[string]int64{{uid: 4}, {uid: 9}}}
	r := newReporter(t, g, nil)
	report(t, r)
	report(t, r)
	report(t, r)
	got := g.reportsOf(uid)
	if len(got) != 3 {
		t.Fatalf("reports %+v, want one per report", got)
	}
	if got[0] != got[1] {
		t.Fatalf("reports %+v and %+v, want the same observation sent again", got[0], got[1])
	}
	if got[2].Version != 9 {
		t.Fatalf("third report at version %d, want 9, the version got for it", got[2].Version)
	}
}

// Version 0 is an environment the outbox holds no acknowledged apply of, and a registered
// environment with no release has nothing to observe: neither is reported.
func TestReporterReportsOnlyWhatItCanObserveAtAVersion(t *testing.T) {
	unacked := delivered(t, "not acknowledged")
	bare := newEnv(t, 1)
	g := &statusGateway{versions: map[string]int64{unacked.id.EnvironmentUID: 0, bare.id.EnvironmentUID: 2}}
	report(t, newReporter(t, g, nil))
	if got := append(g.reportsOf(unacked.id.EnvironmentUID), g.reportsOf(bare.id.EnvironmentUID)...); len(got) != 0 {
		t.Fatalf("reports %+v, want none", got)
	}
}

// A release in the environment's namespace that names another environment is not this
// environment's to report.
func TestReporterReportsOnlyTheEnvironmentsRelease(t *testing.T) {
	e := delivered(t, "foreign")
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 2}}
	other := "0f000000-0000-4000-8000-000000000098"
	report(t, newReporter(t, g, func(c *deliveryagent.ReporterConfig) {
		c.Reader = foreignReader{Reader: agent, environmentUID: other}
	}))
	if got := append(g.reportsOf(e.id.EnvironmentUID), g.reportsOf(other)...); len(got) != 0 {
		t.Fatalf("reports %+v, want none", got)
	}
}

// Readiness and its generation come from the Ready condition alone: a Ready condition of
// an earlier generation reports that generation, and another condition at the current one
// does not stand in for it.
func TestReporterTakesTheReadinessOfTheReadyCondition(t *testing.T) {
	e := delivered(t, "ready one")
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 2}}
	next := e.command(1, 2, "ready two")
	ga := &gateway{}
	wantAck(t, e, next, roundOn(t, newAgent(t, ga, nil), ga, next))
	gen := e.release(t).Generation
	for name, tc := range map[string]struct {
		conds     []metav1.Condition
		wantOG    int64
		wantReady bool
	}{
		"ready of an earlier generation": {[]metav1.Condition{ready(metav1.ConditionTrue, gen-1)}, gen - 1, true},
		"not ready":                      {[]metav1.Condition{ready(metav1.ConditionFalse, gen)}, gen, false},
		"another condition only": {[]metav1.Condition{{
			Type: loopruntimev1.TypeReconciling, Status: metav1.ConditionTrue, ObservedGeneration: gen,
		}}, 0, false},
		"no condition": {nil, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			e.setConditions(t, tc.conds...)
			g.mu.Lock()
			g.reports = nil
			g.mu.Unlock()
			report(t, newReporter(t, g, nil))
			got := onlyReport(t, g, e.id.EnvironmentUID)
			if got.ObservedGeneration != tc.wantOG || got.Ready != tc.wantReady || got.Generation != gen || got.Revision != 2 {
				t.Fatalf("report %+v, want generation %d, observed %d, ready %v at revision 2", got, gen, tc.wantOG, tc.wantReady)
			}
		})
	}
}

// registrations reads as the agent does and lists extra registrations with the cell's.
type registrations struct {
	client.Reader
	extra []loopruntimev1.EnvironmentRegistration
}

func (r registrations) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := r.Reader.List(ctx, list, opts...); err != nil {
		return err
	}
	if regs, ok := list.(*loopruntimev1.EnvironmentRegistrationList); ok {
		regs.Items = append(regs.Items, r.extra...)
	}
	return nil
}

func registration(uid, cell string, namespaces ...string) loopruntimev1.EnvironmentRegistration {
	reg := loopruntimev1.EnvironmentRegistration{Spec: loopruntimev1.EnvironmentRegistrationSpec{
		Identity: loopruntimev1.EnvironmentIdentity{EnvironmentUID: uid}, CellID: cell,
	}}
	for _, ns := range namespaces {
		reg.Spec.Namespaces = append(reg.Spec.Namespaces, loopruntimev1.AuthorizedNamespace{Name: ns, Role: loopruntimev1.NamespaceRoleApp})
	}
	return reg
}

// The versions are asked for at most cellapi.MaxVersionsBatch environments at a time, and
// each answer is taken in the order asked. Only environments of this cell with one
// registration and one App namespace are asked for.
func TestReporterAsksForTheCellsVersionsInBatches(t *testing.T) {
	a := delivered(t, "batch a")
	b := delivered(t, "batch b")
	var extra []loopruntimev1.EnvironmentRegistration
	for i := range cellapi.MaxVersionsBatch {
		extra = append(extra, registration(uuidFor(0x0e, int64(i)), cellID, fmt.Sprintf("absent-%d", i)))
	}
	twice := uuidFor(0x0d, 1)
	extra = append(extra,
		registration(uuidFor(0x0d, 0), "cell-1", "elsewhere"),
		registration(twice, cellID, "twice-1"), registration(twice, cellID, "twice-2"),
		registration(uuidFor(0x0d, 2), cellID, "two-1", "two-2"),
		registration(uuidFor(0x0d, 3), cellID),
	)
	g := &statusGateway{versions: map[string]int64{a.id.EnvironmentUID: 7, b.id.EnvironmentUID: 8}}
	report(t, newReporter(t, g, func(c *deliveryagent.ReporterConfig) {
		c.Reader = registrations{Reader: agent, extra: extra}
	}))
	asked := map[string]bool{}
	for _, batch := range g.asked {
		if len(batch) > cellapi.MaxVersionsBatch {
			t.Fatalf("a batch of %d versions, above %d", len(batch), cellapi.MaxVersionsBatch)
		}
		for _, uid := range batch {
			if asked[uid] {
				t.Fatalf("version of %s asked twice in one report", uid)
			}
			asked[uid] = true
		}
	}
	for i := range cellapi.MaxVersionsBatch {
		if !asked[uuidFor(0x0e, int64(i))] {
			t.Fatalf("version of registered environment %d not asked", i)
		}
	}
	for i := range int64(4) {
		if asked[uuidFor(0x0d, i)] {
			t.Fatalf("version of %s asked: another cell's, registered twice, or not one App namespace", uuidFor(0x0d, i))
		}
	}
	if len(g.asked) < 2 {
		t.Fatalf("%d versions requests for more than %d environments", len(g.asked), cellapi.MaxVersionsBatch)
	}
	if got := onlyReport(t, g, a.id.EnvironmentUID); got.Version != 7 {
		t.Fatalf("report of a at version %d, want 7", got.Version)
	}
	if got := onlyReport(t, g, b.id.EnvironmentUID); got.Version != 8 {
		t.Fatalf("report of b at version %d, want 8", got.Version)
	}
}

// A refusal of the cell stops the report; a stale status or any other failure of one
// environment leaves the others.
func TestReporterActsOnTheGatewaysAnswers(t *testing.T) {
	forbidden := &cellapi.RefusalError{StatusCode: 403, Code: cellapi.CodeForbidden, Message: "not admitted"}
	a := delivered(t, "answers a")
	b := delivered(t, "answers b")
	versions := map[string]int64{a.id.EnvironmentUID: 2, b.id.EnvironmentUID: 2}

	g := &statusGateway{versions: versions, versionsErr: forbidden}
	if _, err := newReporter(t, g, nil).Report(context.Background()); !errors.Is(err, deliveryagent.ErrNotServed) {
		t.Fatalf("Report with the versions refused = %v, want ErrNotServed", err)
	}
	g = &statusGateway{versions: versions, versionsErr: errLost}
	if _, err := newReporter(t, g, nil).Report(context.Background()); !errors.Is(err, cellapi.ErrUnavailable) {
		t.Fatalf("Report with the versions lost = %v, want the loss", err)
	}

	// A stale status is the protocol at work, not a fault: it is not logged as an error.
	for name, tc := range map[string]struct {
		refusal   error
		wantError bool
	}{
		"stale":   {&cellapi.RefusalError{StatusCode: 409, Code: cellapi.CodeStatusStale, Message: "moved"}, false},
		"refused": {&cellapi.RefusalError{StatusCode: 400, Code: cellapi.CodeInvalidRequest, Message: "bad"}, true},
		"lost":    {errLost, true},
	} {
		t.Run(name, func(t *testing.T) {
			g := &statusGateway{versions: versions, reportErr: map[string]error{}}
			first, second := a, b
			if b.id.EnvironmentUID < a.id.EnvironmentUID {
				first, second = b, a
			}
			g.reportErr[first.id.EnvironmentUID] = tc.refusal
			var errorsLogged atomic.Int64
			sink := funcr.New(func(prefix, args string) {
				if strings.Contains(args, `"error"`) {
					errorsLogged.Add(1)
				}
			}, funcr.Options{})
			r := newReporter(t, g, func(c *deliveryagent.ReporterConfig) { c.Log = sink })
			if _, err := r.Report(context.Background()); err != nil {
				t.Fatalf("Report = %v, want the other environments reported", err)
			}
			onlyReport(t, g, second.id.EnvironmentUID)
			if logged := errorsLogged.Load() > 0; logged != tc.wantError {
				t.Fatalf("an error logged: %v, want %v", logged, tc.wantError)
			}
		})
	}

	g = &statusGateway{versions: versions, reportErr: map[string]error{a.id.EnvironmentUID: forbidden, b.id.EnvironmentUID: forbidden}}
	if _, err := newReporter(t, g, nil).Report(context.Background()); !errors.Is(err, deliveryagent.ErrNotServed) {
		t.Fatalf("Report with the status refused = %v, want ErrNotServed", err)
	}
	if n := len(g.reportsOf(a.id.EnvironmentUID)) + len(g.reportsOf(b.id.EnvironmentUID)); n != 1 {
		t.Fatalf("%d reports after the cell was refused, want the report to stop at the first", n)
	}
}

// Start waits the interval after a report, backs off after failures up to the bound and
// from the start again after a success, and stops with its context.
func TestReporterPacesItsReports(t *testing.T) {
	newEnv(t, 1) // a registration, so each report asks for versions
	g := &statusGateway{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newReporter(t, g, func(c *deliveryagent.ReporterConfig) {
		c.Interval, c.MaxBackoff = time.Second, 3*time.Second
		c.Sleep = func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			setErr := func(err error) {
				g.mu.Lock()
				g.versionsErr = err
				g.mu.Unlock()
			}
			switch len(waits) {
			case 1, 5:
				setErr(errLost)
			case 4:
				setErr(nil)
			case 6:
				cancel()
				return context.Canceled
			}
			return nil
		}
	})
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	want := []time.Duration{time.Second, time.Second, 2 * time.Second, 3 * time.Second, time.Second, time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
}

// H2 of StatusVersion: the reporter runs only under the manager's leader election.
func TestReporterRunsOnlyUnderTheElection(t *testing.T) {
	if !newReporter(t, &statusGateway{}, nil).NeedLeaderElection() {
		t.Fatal("the reporter runs outside the leader election")
	}
}

func TestNewReporterRefusesAConfigurationItCannotRun(t *testing.T) {
	ok := deliveryagent.ReporterConfig{
		CellID: cellID, PlatformNamespace: "p", Gateway: &statusGateway{}, Reader: agent, ReadTimeout: time.Second,
		Interval: time.Second, MaxBackoff: time.Second,
	}
	if _, err := deliveryagent.NewReporter(ok); err != nil {
		t.Fatalf("NewReporter = %v", err)
	}
	for name, mutate := range map[string]func(*deliveryagent.ReporterConfig){
		"no cell":         func(c *deliveryagent.ReporterConfig) { c.CellID = "" },
		"no namespace":    func(c *deliveryagent.ReporterConfig) { c.PlatformNamespace = "" },
		"no gateway":      func(c *deliveryagent.ReporterConfig) { c.Gateway = nil },
		"no reader":       func(c *deliveryagent.ReporterConfig) { c.Reader = nil },
		"no read timeout": func(c *deliveryagent.ReporterConfig) { c.ReadTimeout = 0 },
		"no interval":     func(c *deliveryagent.ReporterConfig) { c.Interval = 0 },
		"short backoff":   func(c *deliveryagent.ReporterConfig) { c.MaxBackoff = time.Millisecond },
	} {
		cfg := ok
		mutate(&cfg)
		if _, err := deliveryagent.NewReporter(cfg); err == nil {
			t.Errorf("%s: NewReporter succeeded", name)
		}
	}
}

// stuckReader answers nothing to a read of the namespaces in stuck until the read's
// context ends: an answer that never comes, on a connection still open.
type stuckReader struct {
	client.Reader
	t     *testing.T
	stuck map[string]bool
	list  bool
}

func (r stuckReader) wait(ctx context.Context) error {
	guard := time.NewTimer(time.Minute)
	defer guard.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-guard.C:
		r.t.Error("a read of the reporter has no bound")
		return errors.New("unbounded read")
	}
}

func (r stuckReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if r.stuck[key.Namespace] {
		return r.wait(ctx)
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r stuckReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if r.list {
		return r.wait(ctx)
	}
	return r.Reader.List(ctx, list, opts...)
}

// A read of the API server that never answers costs one environment its report, not the
// environments after it nor the reports after this one: each read has its own bound.
func TestReporterBoundsEachRead(t *testing.T) {
	a := delivered(t, "stuck a")
	b := delivered(t, "stuck b")
	g := &statusGateway{versions: map[string]int64{a.id.EnvironmentUID: 2, b.id.EnvironmentUID: 2}}
	first, second := a, b
	if b.id.EnvironmentUID < a.id.EnvironmentUID {
		first, second = b, a
	}
	stuck := stuckReader{Reader: agent, t: t, stuck: map[string]bool{first.namespace: true}}
	report(t, newReporter(t, g, func(c *deliveryagent.ReporterConfig) {
		c.Reader, c.ReadTimeout = stuck, 100*time.Millisecond
	}))
	if got := g.reportsOf(first.id.EnvironmentUID); len(got) != 0 {
		t.Fatalf("reports of the environment whose read never answered: %+v", got)
	}
	onlyReport(t, g, second.id.EnvironmentUID)

	stuck.list = true
	r := newReporter(t, g, func(c *deliveryagent.ReporterConfig) { c.Reader, c.ReadTimeout = stuck, 100*time.Millisecond })
	if _, err := r.Report(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Report with a list that never answers = %v, want its deadline", err)
	}
}

// The reporter reads again on every report: after the release is deleted and created
// again, with the same key and snapshot, the same reporter reports the new UID and its
// own conditions at the version it got for it, not what it read of the old one.
func TestReporterReadsARecreatedReleaseAgain(t *testing.T) {
	e := delivered(t, "recreated")
	old := e.release(t)
	e.setConditions(t, ready(metav1.ConditionTrue, old.Generation))
	uid := e.id.EnvironmentUID
	g := &statusGateway{versions: map[string]int64{uid: 4}, next: []map[string]int64{{uid: 5}}}
	r := newReporter(t, g, nil)
	report(t, r)
	if err := cell.Admin.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	ga := &gateway{}
	again := e.command(1, 1, "recreated")
	wantAck(t, e, again, roundOn(t, newAgent(t, ga, nil), ga, again))
	recreated := e.release(t)
	if recreated.UID == old.UID {
		t.Fatal("the release was not created again")
	}
	report(t, r)
	got := g.reportsOf(uid)
	if len(got) != 2 {
		t.Fatalf("reports %+v, want two", got)
	}
	want := cellapi.Status{
		EnvironmentUID: uid, Version: 5, ResourceUID: string(recreated.UID), PlacementEpoch: 1, Revision: 1,
		Generation: recreated.Generation, SnapshotDigest: digest([]byte("recreated")),
	}
	if got[1] != want {
		t.Fatalf("report after the recreation %+v, want %+v", got[1], want)
	}
}
