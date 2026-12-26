// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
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
	// outcomes is the outcome answered for each environment's candidate (none for any
	// other); candidates records, for each environment, the candidate of each request that
	// named it. The envtest API server is shared by the package's tests, so a request also
	// names the releases other tests left behind.
	outcomes   map[string]string
	candidates map[string][]cellapi.CandidateRef
	reports    []cellapi.Status
	// observeOutcome answers every Observe (taken when empty), unless observeErr.
	observeOutcome string
	observeErr     error
	observations   []cellapi.Observation
	// order is "observe" or the environment of each status, in the order asked.
	order []string
}

func (g *statusGateway) Observe(_ context.Context, o cellapi.Observation) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.observations = append(g.observations, o)
	g.order = append(g.order, "observe")
	if g.observeErr != nil {
		return "", g.observeErr
	}
	if g.observeOutcome == "" {
		return cellapi.OutcomeTaken, nil
	}
	return g.observeOutcome, nil
}

func (g *statusGateway) StatusVersions(_ context.Context, uids []string, candidates []cellapi.CandidateRef) ([]int64, []cellapi.CandidateOutcome, error) {
	g.mu.Lock()
	g.asked = append(g.asked, append([]string(nil), uids...))
	if g.candidates == nil {
		g.candidates = map[string][]cellapi.CandidateRef{}
	}
	for i, uid := range uids {
		g.candidates[uid] = append(g.candidates[uid], candidates[i])
	}
	if g.versionsErr != nil {
		g.mu.Unlock()
		return nil, nil, g.versionsErr
	}
	out := make([]int64, len(uids))
	outcomes := make([]cellapi.CandidateOutcome, len(uids))
	for i, uid := range uids {
		out[i] = g.versions[uid]
		outcomes[i] = cellapi.CandidateOutcome{Outcome: cellapi.CandidateNone}
		if o, ok := g.outcomes[uid]; ok && candidates[i].Revision != 0 {
			outcomes[i].Outcome = o
		}
	}
	if len(g.next) > 0 {
		g.versions, g.next = g.next[0], g.next[1:]
	}
	hook := g.onVersions
	g.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, outcomes, nil
}

func (g *statusGateway) ReportStatus(_ context.Context, s cellapi.Status) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reports = append(g.reports, s)
	g.order = append(g.order, s.EnvironmentUID)
	return true, g.reportErr[s.EnvironmentUID]
}

// reportsOf returns the reports of one environment, in the order sent.
// orderOf is order with the statuses of other environments left out.
func (g *statusGateway) orderOf(uid string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, o := range g.order {
		if o == "observe" || o == uid {
			out = append(out, o)
		}
	}
	return out
}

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
		CellID: cellID, PlatformNamespace: celltest.PlatformNamespace, Gateway: g, Reader: agent, StatusWriter: agent.Status(),
		Interval: time.Second, MaxBackoff: time.Minute,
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

// onlyUnavailable wants the one report of uid to say it could not be observed, and why.
func onlyUnavailable(t *testing.T, g *statusGateway, uid, reason string) {
	t.Helper()
	got := onlyReport(t, g, uid)
	if len(g.observations) == 0 {
		t.Fatalf("report of %s %+v sent in no opened report", uid, got)
	}
	// The status names the report the pass opened.
	opened := g.observations[len(g.observations)-1]
	want := cellapi.Status{EnvironmentUID: uid, SessionID: opened.SessionID, ReportSeq: opened.ReportSeq, UnavailableReason: reason}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report of %s %+v, want only that it is unavailable: %s", uid, got, reason)
	}
}

func onlyReport(t *testing.T, g *statusGateway, uid string) cellapi.Status {
	t.Helper()
	got := g.reportsOf(uid)
	if len(got) != 1 {
		t.Fatalf("reports of %s: %+v, want one", uid, got)
	}
	return got[0]
}

// Each report asks how the operation of the release's revision stands, and puts a terminal
// outcome on the release once the operator admitted that revision; one in flight is asked
// again by the next report.
func TestReporterRecordsTheTerminalOutcomeOfTheRelease(t *testing.T) {
	e := delivered(t, "snapshot one")
	e.admit(t)
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 1}, outcomes: map[string]string{e.id.EnvironmentUID: cellapi.CandidateInFlight}}
	r := newReporter(t, g, nil)
	report(t, r)
	if got := e.release(t).Status.CandidateOutcome; got != nil {
		t.Fatalf("outcome %+v recorded for an operation in flight", got)
	}
	if want := []cellapi.CandidateRef{{PlacementEpoch: 1, Revision: 1}}; !reflect.DeepEqual(g.candidates[e.id.EnvironmentUID], want) {
		t.Fatalf("asked about %+v for the release, want %+v", g.candidates[e.id.EnvironmentUID], want)
	}
	g.mu.Lock()
	g.outcomes[e.id.EnvironmentUID] = cellapi.CandidateSucceeded
	g.mu.Unlock()
	report(t, r)
	want := loopruntimev1.CandidateOutcome{Epoch: 1, Revision: 1, Outcome: loopruntimev1.CandidateSucceeded}
	if got := e.release(t).Status.CandidateOutcome; got == nil || *got != want {
		t.Fatalf("outcome %+v, want %+v", got, want)
	}
	if got := onlyReportOf(t, g, e.id.EnvironmentUID, 2); got.Revision != 1 {
		t.Fatalf("second report %+v, want the release's revision 1", got)
	}
}

// Only a revision the operator admitted may be its candidate: the reporter records nothing
// for one it did not admit, and records the outcome once it did.
func TestReporterRecordsOnlyARevisionTheOperatorAdmitted(t *testing.T) {
	e := delivered(t, "snapshot one")
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 1}, outcomes: map[string]string{e.id.EnvironmentUID: cellapi.CandidateFailed}}
	r := newReporter(t, g, nil)
	report(t, r)
	if got := e.release(t).Status.CandidateOutcome; got != nil {
		t.Fatalf("outcome %+v recorded for a revision the operator never admitted", got)
	}
	e.admit(t)
	report(t, r)
	want := loopruntimev1.CandidateOutcome{Epoch: 1, Revision: 1, Outcome: loopruntimev1.CandidateFailed}
	if got := e.release(t).Status.CandidateOutcome; got == nil || *got != want {
		t.Fatalf("outcome %+v after the operator admitted the revision, want %+v", got, want)
	}
}

// onlyReportOf wants n reports of uid and returns the last.
func onlyReportOf(t *testing.T, g *statusGateway, uid string, n int) cellapi.Status {
	t.Helper()
	got := g.reportsOf(uid)
	if len(got) != n {
		t.Fatalf("reports of %s: %+v, want %d", uid, got, n)
	}
	return got[n-1]
}

// The report is the release as the API server holds it, with the version got for it.
func TestReporterReportsTheReleaseAtTheVersionItGot(t *testing.T) {
	e := delivered(t, "snapshot one")
	r := e.release(t)
	e.setConditions(t, ready(metav1.ConditionTrue, r.Generation))
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 5}}
	report(t, newReporter(t, g, nil))
	got := onlyReport(t, g, e.id.EnvironmentUID)
	want := cellapi.Status{
		EnvironmentUID: e.id.EnvironmentUID, SessionID: g.observations[0].SessionID, ReportSeq: 1,
		Version: 5, ResourceUID: string(r.UID), PlacementEpoch: 1, Revision: 1,
		Generation: r.Generation, ObservedGeneration: r.Generation, Ready: true, SnapshotDigest: digest([]byte("snapshot one")),
		Components: []cellapi.Component{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report %+v, want %+v", got, want)
	}
}

// A release that holds its snapshot in gzip reports the digest of the canonical bytes, the
// one the API recorded.
func TestReporterReportsTheCanonicalDigestOfAGzipRelease(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	cmd := e.command(1, 1, "canonical snapshot")
	encoded, err := cellapi.EncodeSnapshotGzip(cmd.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Snapshot, cmd.SnapshotEncoding = encoded, cellapi.SnapshotEncodingGzip
	wantAck(t, e, cmd, roundOn(t, newAgent(t, g, nil), g, cmd))
	sg := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 1}}
	report(t, newReporter(t, sg, nil))
	if got := onlyReport(t, sg, e.id.EnvironmentUID); got.SnapshotDigest != digest([]byte("canonical snapshot")) {
		t.Fatalf("reported digest %s, want the canonical bytes' %s", got.SnapshotDigest, digest([]byte("canonical snapshot")))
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
	for i, s := range got {
		if s.SessionID != got[0].SessionID || s.ReportSeq != int64(i+1) {
			t.Fatalf("report %d in session %s at %d, want session %s at %d", i, s.SessionID, s.ReportSeq, got[0].SessionID, i+1)
		}
	}
	again := got[1]
	again.ReportSeq = got[0].ReportSeq
	if !reflect.DeepEqual(got[0], again) {
		t.Fatalf("reports %+v and %+v, want the same observation sent again", got[0], got[1])
	}
	if got[2].Version != 9 {
		t.Fatalf("third report at version %d, want 9, the version got for it", got[2].Version)
	}
}

// Version 0 is an environment the outbox holds no acknowledged apply of: it is not the
// cell's yet, and nothing is reported of it. A registered environment at a version with
// no release is reported as unavailable: RELEASE_MISSING.
func TestReporterReportsAnEnvironmentWithoutAReleaseAsUnavailable(t *testing.T) {
	unacked := delivered(t, "not acknowledged")
	bare := newEnv(t, 1)
	g := &statusGateway{versions: map[string]int64{unacked.id.EnvironmentUID: 0, bare.id.EnvironmentUID: 2}}
	report(t, newReporter(t, g, nil))
	if got := g.reportsOf(unacked.id.EnvironmentUID); len(got) != 0 {
		t.Fatalf("reports %+v of an environment at version 0, want none", got)
	}
	onlyUnavailable(t, g, bare.id.EnvironmentUID, cellapi.UnavailableReleaseMissing)
}

// A release in the environment's namespace that names another environment is not this
// environment's to report: the environment's release is missing.
func TestReporterReportsOnlyTheEnvironmentsRelease(t *testing.T) {
	e := delivered(t, "foreign")
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 2}}
	other := "0f000000-0000-4000-8000-000000000098"
	report(t, newReporter(t, g, func(c *deliveryagent.ReporterConfig) {
		c.Reader = foreignReader{Reader: agent, environmentUID: other}
	}))
	if got := g.reportsOf(other); len(got) != 0 {
		t.Fatalf("reports %+v of the other environment, want none", got)
	}
	onlyUnavailable(t, g, e.id.EnvironmentUID, cellapi.UnavailableReleaseMissing)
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
// registration and one App namespace are asked for; one registered twice, or with no App
// namespace or two, is reported as unavailable with the reason, and another cell's is not
// reported at all.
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
	if got := g.reportsOf(uuidFor(0x0d, 0)); len(got) != 0 {
		t.Fatalf("reports %+v of another cell's environment", got)
	}
	onlyUnavailable(t, g, twice, cellapi.UnavailableDuplicateRegistration)
	onlyUnavailable(t, g, uuidFor(0x0d, 2), cellapi.UnavailableAppNamespaceAmbiguous)
	onlyUnavailable(t, g, uuidFor(0x0d, 3), cellapi.UnavailableAppNamespaceAmbiguous)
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
		CellID: cellID, PlatformNamespace: "p", Gateway: &statusGateway{}, Reader: agent, StatusWriter: agent.Status(),
		Interval: time.Second, MaxBackoff: time.Second,
	}
	if _, err := deliveryagent.NewReporter(ok); err != nil {
		t.Fatalf("NewReporter = %v", err)
	}
	for name, mutate := range map[string]func(*deliveryagent.ReporterConfig){
		"no cell":          func(c *deliveryagent.ReporterConfig) { c.CellID = "" },
		"no namespace":     func(c *deliveryagent.ReporterConfig) { c.PlatformNamespace = "" },
		"no gateway":       func(c *deliveryagent.ReporterConfig) { c.Gateway = nil },
		"no reader":        func(c *deliveryagent.ReporterConfig) { c.Reader = nil },
		"no status writer": func(c *deliveryagent.ReporterConfig) { c.StatusWriter = nil },
		"no interval":      func(c *deliveryagent.ReporterConfig) { c.Interval = 0 },
		"short backoff":    func(c *deliveryagent.ReporterConfig) { c.MaxBackoff = time.Millisecond },
	} {
		cfg := ok
		mutate(&cfg)
		if _, err := deliveryagent.NewReporter(cfg); err == nil {
			t.Errorf("%s: NewReporter succeeded", name)
		}
	}
}

// failingReader fails every read of the namespaces in failing, and the list when list is
// set.
type failingReader struct {
	client.Reader
	failing map[string]bool
	list    bool
}

var errRead = errors.New("the API server did not answer")

func (r failingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if r.failing[key.Namespace] {
		return errRead
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r failingReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if r.list {
		return errRead
	}
	return r.Reader.List(ctx, list, opts...)
}

// A read of the API server that fails costs one environment its report, which says so,
// not the environments after it; a list that fails is the report's failure.
func TestReporterReportsTheOthersAfterAFailedRead(t *testing.T) {
	a := delivered(t, "failed a")
	b := delivered(t, "failed b")
	g := &statusGateway{versions: map[string]int64{a.id.EnvironmentUID: 2, b.id.EnvironmentUID: 2}}
	first, second := a, b
	if b.id.EnvironmentUID < a.id.EnvironmentUID {
		first, second = b, a
	}
	failing := failingReader{Reader: agent, failing: map[string]bool{first.namespace: true}}
	report(t, newReporter(t, g, func(c *deliveryagent.ReporterConfig) { c.Reader = failing }))
	onlyUnavailable(t, g, first.id.EnvironmentUID, cellapi.UnavailableReadFailed)
	onlyReport(t, g, second.id.EnvironmentUID)

	failing.list = true
	r := newReporter(t, g, func(c *deliveryagent.ReporterConfig) { c.Reader = failing })
	if _, err := r.Report(context.Background()); !errors.Is(err, errRead) {
		t.Fatalf("Report with a list that failed = %v, want its error", err)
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
	e.recreateNamespace(t, 1)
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
		EnvironmentUID: uid, SessionID: got[0].SessionID, ReportSeq: 2,
		Version: 5, ResourceUID: string(recreated.UID), PlacementEpoch: 1, Revision: 1,
		Generation: recreated.Generation, SnapshotDigest: digest([]byte("recreated")), Components: []cellapi.Component{},
	}
	if !reflect.DeepEqual(got[1], want) {
		t.Fatalf("report after the recreation %+v, want %+v", got[1], want)
	}
}

// CellDeadlines' Connect and Send: each report opens the next report of the reporter's
// session before any status, and every status names that session and report. A new
// reporter, and every Start, is a new session counted from 1.
func TestReporterOpensEachReportOfItsSessionBeforeItsStatuses(t *testing.T) {
	e := delivered(t, "session")
	uid := e.id.EnvironmentUID
	g := &statusGateway{versions: map[string]int64{uid: 3}}
	r := newReporter(t, g, nil)
	report(t, r)
	report(t, r)
	session := g.observations[0].SessionID
	if want := []cellapi.Observation{{SessionID: session, ReportSeq: 1}, {SessionID: session, ReportSeq: 2}}; session == "" ||
		!reflect.DeepEqual(g.observations, want) {
		t.Fatalf("observations %+v, want reports 1 and 2 of one session", g.observations)
	}
	// The cell holds the registrations of the package's other tests too: only this
	// environment's statuses count.
	if want := []string{"observe", uid, "observe", uid}; !reflect.DeepEqual(g.orderOf(uid), want) {
		t.Fatalf("requests %v, want each report opened before its status", g.orderOf(uid))
	}
	for i, s := range g.reportsOf(uid) {
		if s.SessionID != session || s.ReportSeq != int64(i+1) {
			t.Fatalf("status %d in session %s at report %d, want session %s at report %d", i, s.SessionID, s.ReportSeq, session, i+1)
		}
	}

	report(t, newReporter(t, g, nil))
	if other := g.observations[2]; other.SessionID == session || other.ReportSeq != 1 {
		t.Fatalf("a new reporter opened %+v, want report 1 of a new session", other)
	}

	ctx, cancel := context.WithCancel(context.Background())
	started := newReporter(t, g, func(c *deliveryagent.ReporterConfig) {
		c.Sleep = func(context.Context, time.Duration) error { cancel(); return context.Canceled }
	})
	report(t, started)
	before := g.observations[len(g.observations)-1]
	if err := started.Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if after := g.observations[len(g.observations)-1]; after.SessionID == before.SessionID || after.ReportSeq != 1 {
		t.Fatalf("Start opened %+v after %+v, want report 1 of a new session", after, before)
	}
}

// A report whose opening is refused sends nothing: a session another agent replaced is
// ErrSessionReplaced, a refusal of the cell is ErrNotServed, and a lost answer is the
// report's failure.
func TestReporterSendsNothingInAReportItCouldNotOpen(t *testing.T) {
	e := delivered(t, "not opened")
	uid := e.id.EnvironmentUID
	forbidden := &cellapi.RefusalError{StatusCode: 403, Code: cellapi.CodeForbidden, Message: "not admitted"}
	for name, tc := range map[string]struct {
		g    *statusGateway
		want error
	}{
		"replaced":  {&statusGateway{versions: map[string]int64{uid: 2}, observeOutcome: cellapi.OutcomeStale}, deliveryagent.ErrSessionReplaced},
		"forbidden": {&statusGateway{versions: map[string]int64{uid: 2}, observeErr: forbidden}, deliveryagent.ErrNotServed},
		"lost":      {&statusGateway{versions: map[string]int64{uid: 2}, observeErr: errLost}, cellapi.ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := newReporter(t, tc.g, nil).Report(context.Background()); !errors.Is(err, tc.want) {
				t.Fatalf("Report = %v, want %v", err, tc.want)
			}
			if len(tc.g.asked) != 0 || len(tc.g.reports) != 0 {
				t.Fatalf("asked %v and reported %+v in a report that was not opened", tc.g.asked, tc.g.reports)
			}
		})
	}
}

// A session found replaced is not used again: the deposed agent's late report that
// replaced it would refuse it forever. The next report opens a new session, and a
// report that failed otherwise keeps the session.
func TestReporterOpensANewSessionAfterItsSessionWasReplaced(t *testing.T) {
	e := delivered(t, "replaced session")
	uid := e.id.EnvironmentUID
	g := &statusGateway{versions: map[string]int64{uid: 2}, observeErr: errLost}
	rep := newReporter(t, g, nil)
	for range 2 {
		if _, err := rep.Report(context.Background()); !errors.Is(err, cellapi.ErrUnavailable) {
			t.Fatalf("Report = %v, want ErrUnavailable", err)
		}
	}
	if a, b := g.observations[0], g.observations[1]; a.SessionID != b.SessionID || b.ReportSeq != 2 {
		t.Fatalf("after a lost answer the reporter opened %+v after %+v, want report 2 of the same session", b, a)
	}
	g.observeErr, g.observeOutcome = nil, cellapi.OutcomeStale
	if _, err := rep.Report(context.Background()); !errors.Is(err, deliveryagent.ErrSessionReplaced) {
		t.Fatalf("Report = %v, want ErrSessionReplaced", err)
	}
	g.observeOutcome = ""
	if _, err := rep.Report(context.Background()); err != nil {
		t.Fatalf("Report after the replacement = %v", err)
	}
	replaced, next := g.observations[2], g.observations[3]
	if next.SessionID == replaced.SessionID || next.ReportSeq != 1 {
		t.Fatalf("after its session was replaced the reporter opened %+v after %+v, want report 1 of a new session", next, replaced)
	}
	if mine := g.reportsOf(uid); len(mine) != 1 || mine[0].SessionID != next.SessionID {
		t.Fatalf("reported %+v, want one status in the new session", mine)
	}
}

// The status carries the release's components as the cell operator wrote them, so the
// API can tell which components of the intent are healthy.
func TestReporterReportsTheReleasesComponents(t *testing.T) {
	e := delivered(t, "components")
	operator := cell.As(t, celltest.ServiceAccount(celltest.OperatorSA))
	rel := e.release(t)
	rel.Status.Components = []loopruntimev1.ComponentStatus{
		{Name: "web", Role: "server-direct", Epoch: 1, Revision: 1, Generation: rel.Generation, State: loopruntimev1.ComponentReady, Reason: "Available", Message: "not reported"},
		{Name: "jobs", Role: "worker-replicas", Epoch: 1, Revision: 1, Generation: rel.Generation, State: loopruntimev1.ComponentProgressing, Reason: "RolloutInProgress"},
	}
	if err := operator.Status().Update(context.Background(), rel); err != nil {
		t.Fatalf("update the release's components: %v", err)
	}
	g := &statusGateway{versions: map[string]int64{e.id.EnvironmentUID: 2}}
	report(t, newReporter(t, g, nil))
	want := []cellapi.Component{
		{Name: "web", Role: "server-direct", Epoch: 1, Revision: 1, Generation: rel.Generation, State: "Ready", Reason: "Available"},
		{Name: "jobs", Role: "worker-replicas", Epoch: 1, Revision: 1, Generation: rel.Generation, State: "Progressing", Reason: "RolloutInProgress"},
	}
	got := onlyReport(t, g, e.id.EnvironmentUID).Components
	sortComponents := func(cs []cellapi.Component) {
		sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
	}
	sortComponents(got)
	sortComponents(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("components %+v, want %+v", got, want)
	}
}
