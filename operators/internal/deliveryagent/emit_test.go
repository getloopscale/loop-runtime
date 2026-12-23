// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// The status emitter (StatusEmission.tla, and StatusBinding.tla's Emit under H3): each
// status is what the agent observes of the release, under a sequence reserved in the
// environment's status record, and is sent only if the release is still the one observed.

// delivered gives the environment a release at revision 1, through the agent, with its
// status record.
func delivered(t *testing.T, e *env) {
	t.Helper()
	g := &gateway{}
	a := newAgent(t, g, nil)
	cmd := e.command(1, 1, "emitted")
	wantAck(t, e, cmd, roundOn(t, a, g, cmd))
}

// setReady writes the operator's Ready condition on the release, as the cell operator.
func setReady(t *testing.T, e *env, ready metav1.ConditionStatus, observedGeneration int64) {
	t.Helper()
	operator := cell.As(t, celltest.ServiceAccount(celltest.OperatorSA))
	r := e.release(t)
	meta.SetStatusCondition(&r.Status.Conditions, metav1.Condition{
		Type: loopruntimev1.TypeReady, Status: ready, Reason: "Test", ObservedGeneration: observedGeneration,
	})
	if err := operator.Status().Update(context.Background(), r); err != nil {
		t.Fatalf("set Ready %s on the release: %v", ready, err)
	}
}

func emit(t *testing.T, a *deliveryagent.Agent) {
	t.Helper()
	if err := a.Emit(context.Background()); err != nil {
		t.Fatalf("Emit = %v", err)
	}
}

func refusal(code string) error {
	return &cellapi.RefusalError{StatusCode: http.StatusConflict, Code: code, Message: "refused"}
}

// Observe, Reserve and Send: the status names the release and the record the cell holds,
// carries the sequence the reservation left in the record, and reports the release's key,
// generation, digest and Ready condition as the operator left it, here about the
// generation before the agent wrote revision 2: whoever decides on readiness compares
// the two generations.
func TestAgentReportsWhatItObservesUnderAReservedSequence(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	first := e.release(t).Generation
	setReady(t, e, metav1.ConditionTrue, first)
	g := &gateway{}
	a := newAgent(t, g, nil)
	next := e.command(1, 2, "emitted again")
	wantAck(t, e, next, roundOn(t, a, g, next))
	emit(t, a)

	r, rec := e.release(t), e.statusRecord(t)
	got := g.statusesOf(e)
	want := cellapi.Status{
		EnvironmentUID: e.id.EnvironmentUID, ResourceUID: string(r.UID), RecordUID: string(rec.UID), Seq: 2,
		PlacementEpoch: 1, Revision: 2, Generation: r.Generation, ObservedGeneration: first, Ready: true,
		SnapshotDigest: digest(r.Spec.Snapshot),
	}
	if len(got) != 1 || got[0] != want || rec.Spec.Sequence != 2 || r.Generation == first {
		t.Fatalf("statuses %+v with the record at %d, want one %+v at sequence 2", got, rec.Spec.Sequence, want)
	}
}

// Ready is true only for a Ready condition that is True.
func TestAgentReportsReadyOnlyForATrueCondition(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	a := newAgent(t, g, nil)
	for _, c := range []metav1.ConditionStatus{metav1.ConditionUnknown, metav1.ConditionFalse, metav1.ConditionTrue} {
		setReady(t, e, c, e.release(t).Generation)
		emit(t, a)
	}
	got := g.statusesOf(e)
	if len(got) != 3 || got[0].Ready || got[1].Ready || !got[2].Ready {
		t.Fatalf("statuses %+v, want Ready false, false, then true", got)
	}
}

// H3 of StatusBinding: the agent keeps sending its newest status, changed or not. A status
// that was lost, or that the API refused while the acknowledgement or the rebind that makes
// it acceptable was still to come, is followed by the same observation under a higher
// sequence, which the API can accept: the sequence of a status sent again is never one it
// already accepted.
func TestAgentReportsALostOrRefusedStatusAgainUnderANewSequence(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{statusAnswers: map[string][]error{e.id.EnvironmentUID: {
		errLost, refusal(cellapi.CodeStatusAheadOfAck), refusal(cellapi.CodePairNotBound),
	}}}
	a := newAgent(t, g, nil)
	for range 4 {
		emit(t, a)
	}
	got := g.statusesOf(e)
	if len(got) != 4 {
		t.Fatalf("statuses %+v, want four", got)
	}
	for i := 1; i < len(got); i++ {
		same := got[i]
		same.Seq = got[0].Seq
		if same != got[0] || got[i].Seq <= got[i-1].Seq {
			t.Fatalf("status %d is %+v after %+v, want the same observation under a higher sequence", i, got[i], got[i-1])
		}
	}
	if rec := e.statusRecord(t); rec.Spec.Sequence != got[3].Seq {
		t.Fatalf("record at %d, want the last sequence sent, %d", rec.Spec.Sequence, got[3].Seq)
	}
}

// The reporter, a loop of its own that never claims: it reports, waits StatusInterval and
// reports again, and backs off while the gateway refuses the cell, up to MaxBackoff, then
// from StatusInterval again after a report goes through.
func TestReporterReportsEveryStatusIntervalAndBacksOff(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	forbidden := &cellapi.RefusalError{StatusCode: http.StatusForbidden, Code: cellapi.CodeForbidden, Message: "not served"}
	g := &gateway{
		claimErr:      errLost,
		statusAnswers: map[string][]error{e.id.EnvironmentUID: {nil, forbidden, forbidden, forbidden, nil, forbidden}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.PollInterval, c.StatusInterval, c.MaxBackoff = time.Second, 2*time.Second, 5*time.Second
		c.Sleep = func(_ context.Context, d time.Duration) error {
			if waits = append(waits, d); len(waits) == 6 {
				cancel()
				return context.Canceled
			}
			return nil
		}
	})
	if err := a.Reporter().Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	want := []time.Duration{2 * time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 2 * time.Second, 2 * time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
	if got := g.statusesOf(e); len(got) != 6 {
		t.Fatalf("%d statuses over six reports, want six: %+v", len(got), got)
	}
}

// reserveHook runs after the agent's update of a status record: the reservation.
type reserveHook struct {
	client.Client
	before, after func()
}

func (w *reserveHook) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*loopruntimev1.EnvironmentStatusRecord); ok && w.before != nil {
		w.before()
	}
	err := w.Client.Update(ctx, obj, opts...)
	if _, ok := obj.(*loopruntimev1.EnvironmentStatusRecord); ok && err == nil && w.after != nil {
		w.after()
	}
	return err
}

// Validate: the release changes after the agent observed it, before the reservation lands
// or after. The status is not sent; the sequence is a gap, and the next emission reports
// the new observation under the next sequence.
func TestAgentSendsNothingWhenTheReleaseChangedWhileItReserved(t *testing.T) {
	for _, when := range []string{"before", "after"} {
		t.Run(when, func(t *testing.T) {
			e := newEnv(t, 1)
			delivered(t, e)
			g := &gateway{}
			hook := &reserveHook{Client: agent}
			change := func() {
				hook.before, hook.after = nil, nil
				setReady(t, e, metav1.ConditionTrue, e.release(t).Generation)
			}
			if when == "before" {
				hook.before = change
			} else {
				hook.after = change
			}
			a := newAgent(t, g, func(c *deliveryagent.Config) { c.Writer = hook })
			emit(t, a)
			if got, rec := g.statusesOf(e), e.statusRecord(t); len(got) != 0 || rec.Spec.Sequence != 2 {
				t.Fatalf("statuses %+v with the record at %d, want none and sequence 2 a gap", got, rec.Spec.Sequence)
			}
			emit(t, a)
			if got := g.statusesOf(e); len(got) != 1 || got[0].Seq != 3 || !got[0].Ready {
				t.Fatalf("statuses %+v, want the new observation, ready, at sequence 3", got)
			}
		})
	}
}

// pausedObserve runs once, after the agent's first read of the release: the agent paused
// between Observe and Reserve.
type pausedObserve struct {
	client.Client
	namespace string
	paused    func()
}

func (r *pausedObserve) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Client.Get(ctx, key, obj, opts...)
	if _, ok := obj.(*loopruntimev1.EnvironmentRelease); ok && key.Namespace == r.namespace && r.paused != nil {
		paused := r.paused
		r.paused = nil
		paused()
	}
	return err
}

// Two emitters in inverse order: A observes V1 and pauses; O publishes V2; A', the other
// agent, observes V2, reserves and sends; A reserves above it, reads V2 and drops its
// status. What A observed never reaches the API after the newer V2.
func TestAgentDropsAnObservationOvertakenByAnotherAgent(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	other := newAgent(t, g, nil)
	reader := &pausedObserve{Client: agent, namespace: e.namespace}
	reader.paused = func() {
		setReady(t, e, metav1.ConditionTrue, e.release(t).Generation)
		emit(t, other)
	}
	emit(t, newAgent(t, g, func(c *deliveryagent.Config) { c.Reader = reader }))
	got := g.statusesOf(e)
	if rec := e.statusRecord(t); len(got) != 1 || !got[0].Ready || got[0].Seq != 2 || rec.Spec.Sequence != 3 {
		t.Fatalf("statuses %+v with the record at %d, want only the other agent's ready status at 2 and 3 a gap", got, rec.Spec.Sequence)
	}
}

// The agent stops after its reservation landed, before it sends (the reservation's answer
// is lost, or the process ends). Nothing is sent; the next emission reserves above it.
func TestAgentStoppedAfterItsReservationLeavesAGap(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	a := newAgent(t, g, func(c *deliveryagent.Config) { c.Writer = &lostReservation{Client: agent} })
	emit(t, a)
	if got, rec := g.statusesOf(e), e.statusRecord(t); len(got) != 0 || rec.Spec.Sequence != 2 {
		t.Fatalf("statuses %+v with the record at %d, want none and sequence 2 a gap", got, rec.Spec.Sequence)
	}
	emit(t, newAgent(t, g, nil))
	if got := g.statusesOf(e); len(got) != 1 || got[0].Seq != 3 {
		t.Fatalf("statuses %+v, want one at sequence 3", got)
	}
}

// lostReservation lands every update of a status record and loses its answer.
type lostReservation struct{ client.Client }

func (w *lostReservation) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := w.Client.Update(ctx, obj, opts...); err != nil {
		return err
	}
	return errLost
}

// Validate compares the UID as well as the resourceVersion: a release read again under
// another UID is another release, whatever its resourceVersion.
func TestAgentSendsNothingWhenTheReleaseReadAgainIsAnother(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	reads := 0
	emit(t, newAgent(t, g, func(c *deliveryagent.Config) {
		c.Reader = rewrittenReads{Client: agent, namespace: e.namespace, rewrite: func(r *loopruntimev1.EnvironmentRelease) {
			if reads++; reads == 2 {
				r.UID = "another"
			}
		}}
	}))
	if got := g.statusesOf(e); len(got) != 0 {
		t.Fatalf("statuses %+v, want none", got)
	}
}

// The release is deleted after the reservation: nothing is sent.
func TestAgentSendsNothingWhenTheReleaseIsGoneAfterItReserved(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	hook := &reserveHook{Client: agent}
	hook.after = func() {
		hook.after = nil
		if err := cell.Admin.Delete(context.Background(), e.release(t)); err != nil {
			t.Errorf("delete the release: %v", err)
		}
	}
	emit(t, newAgent(t, g, func(c *deliveryagent.Config) { c.Writer = hook }))
	if got := g.statusesOf(e); len(got) != 0 {
		t.Fatalf("statuses %+v, want none", got)
	}
}

// Reserve is conditional on the record read: another agent reserves in between, and the
// agent sends nothing this time.
func TestAgentSendsNothingWhenTheRecordChangedUnderIt(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	hook := &reserveHook{Client: agent}
	hook.before = func() {
		hook.before = nil
		rec := e.statusRecord(t)
		rec.Spec.Sequence = 7
		if err := cell.Admin.Update(context.Background(), rec); err != nil {
			t.Errorf("the other agent's reservation: %v", err)
		}
	}
	emit(t, newAgent(t, g, func(c *deliveryagent.Config) { c.Writer = hook }))
	if got, rec := g.statusesOf(e), e.statusRecord(t); len(got) != 0 || rec.Spec.Sequence != 7 {
		t.Fatalf("statuses %+v with the record at %d, want none and the other agent's 7", got, rec.Spec.Sequence)
	}
}

// With no status record, the emission creates it, and the creation reserves sequence 1.
func TestAgentCreatesTheRecordToReportWhenThereIsNone(t *testing.T) {
	e := newEnv(t, 1)
	cmd := e.command(1, 1, "created by hand")
	if err := agent.Create(context.Background(), &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: deliveryagent.ReleaseName, Namespace: e.namespace},
		Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: e.id, Epoch: 1, Revision: 1, Snapshot: cmd.Snapshot},
	}); err != nil {
		t.Fatal(err)
	}
	g := &gateway{}
	emit(t, newAgent(t, g, nil))
	rec := e.statusRecord(t)
	if got := g.statusesOf(e); rec == nil || len(got) != 1 || got[0].Seq != 1 || got[0].RecordUID != string(rec.UID) {
		t.Fatalf("statuses %+v with record %+v, want one at sequence 1 of the record created", got, rec)
	}
}

// rewrittenReads rewrites every release read in the namespace.
type rewrittenReads struct {
	client.Client
	namespace string
	rewrite   func(*loopruntimev1.EnvironmentRelease)
}

func (r rewrittenReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Client.Get(ctx, key, obj, opts...)
	if rel, ok := obj.(*loopruntimev1.EnvironmentRelease); ok && err == nil && key.Namespace == r.namespace {
		r.rewrite(rel)
	}
	return err
}

// multiReads applies the rewrites of several namespaces.
type multiReads []rewrittenReads

func (m multiReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	for _, r := range m {
		if key.Namespace == r.namespace {
			return r.Get(ctx, key, obj, opts...)
		}
	}
	return agent.Get(ctx, key, obj, opts...)
}

func (m multiReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return agent.List(ctx, list, opts...)
}

// updateRegistration changes the environment's registration as the tenant controller would.
func updateRegistration(t *testing.T, e *env, change func(*loopruntimev1.EnvironmentRegistrationSpec)) {
	t.Helper()
	reg := &loopruntimev1.EnvironmentRegistration{}
	if err := cell.Admin.Get(context.Background(), client.ObjectKeyFromObject(e.reg), reg); err != nil {
		t.Fatal(err)
	}
	change(&reg.Spec)
	if err := cell.Admin.Update(context.Background(), reg); err != nil {
		t.Fatalf("update the registration of %s: %v", e.namespace, err)
	}
}

// What is not the environment's to report is not reported: an environment with no
// release, one registered in another cell, one with two registrations or two App
// namespaces, and a release that names another environment or another tenant. An
// environment that cannot be reported does not keep the others from being reported.
func TestAgentReportsOnlyTheReleasesOfItsEnvironments(t *testing.T) {
	bare := newEnv(t, 1)
	elsewhere := newEnv(t, 1)
	delivered(t, elsewhere)
	updateRegistration(t, elsewhere, func(s *loopruntimev1.EnvironmentRegistrationSpec) { s.CellID = "cell-1" })
	twice := newEnv(t, 1)
	delivered(t, twice)
	second := twice.reg.DeepCopy()
	second.ObjectMeta = metav1.ObjectMeta{Name: twice.namespace + "-again", Namespace: celltest.PlatformNamespace}
	mustCreate(t, second)
	t.Cleanup(func() { _ = cell.Admin.Delete(context.Background(), second) })
	twoApps := newEnv(t, 1)
	delivered(t, twoApps)
	updateRegistration(t, twoApps, func(s *loopruntimev1.EnvironmentRegistrationSpec) {
		extra := s.Namespaces[0]
		extra.Name, extra.UID = twoApps.namespace+"-extra", "00000000-0000-4000-8000-0000000000ee"
		s.Namespaces = append(s.Namespaces, extra)
	})
	foreign := newEnv(t, 1)
	delivered(t, foreign)
	otherTenant := newEnv(t, 1)
	delivered(t, otherTenant)
	fine := newEnv(t, 1)
	delivered(t, fine)
	g := &gateway{}
	emit(t, newAgent(t, g, func(c *deliveryagent.Config) {
		c.Reader = multiReads{
			{namespace: foreign.namespace, Client: agent, rewrite: func(r *loopruntimev1.EnvironmentRelease) {
				r.Spec.Identity.EnvironmentUID = uuidFor(0x0f, 1)
			}},
			{namespace: otherTenant.namespace, Client: agent, rewrite: func(r *loopruntimev1.EnvironmentRelease) {
				r.Spec.Identity.TenantUID = uuidFor(0x0f, 2)
			}},
		}
	}))
	for name, e := range map[string]*env{
		"no release": bare, "another cell": elsewhere, "two registrations": twice, "two App namespaces": twoApps,
		"another environment": foreign, "another tenant": otherTenant,
	} {
		if got := g.statusesOf(e); len(got) != 0 {
			t.Errorf("%s: statuses %+v, want none", name, got)
		}
	}
	if got := g.statusesOf(fine); len(got) != 1 {
		t.Errorf("statuses %+v of the environment after the others, want one", got)
	}
	if rec := bare.statusRecord(t); rec != nil {
		t.Fatalf("record %+v for an environment with no release, want none", rec.Spec)
	}
}

// The emitter reports a live release whatever the registration says (StatusBinding.tla,
// CheckEmitAlways): after a tombstone, or with the registration at a later epoch, the
// API may still accept the release's status, so a Ready that turned false still
// reaches it.
func TestAgentReportsAReleaseWhateverTheRegistrationSays(t *testing.T) {
	tombstoned := newEnv(t, 1)
	delivered(t, tombstoned)
	updateRegistration(t, tombstoned, func(s *loopruntimev1.EnvironmentRegistrationSpec) {
		s.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	})
	moved := newEnv(t, 1)
	delivered(t, moved)
	updateRegistration(t, moved, func(s *loopruntimev1.EnvironmentRegistrationSpec) { s.Epoch = 2 })
	for _, e := range []*env{tombstoned, moved} {
		setReady(t, e, metav1.ConditionFalse, e.release(t).Generation)
	}
	g := &gateway{}
	emit(t, newAgent(t, g, nil))
	for name, e := range map[string]*env{"under a tombstone": tombstoned, "an epoch left": moved} {
		if got := g.statusesOf(e); len(got) != 1 || got[0].Ready || got[0].PlacementEpoch != 1 {
			t.Errorf("%s: statuses %+v, want one at epoch 1, not ready", name, got)
		}
	}
}

// A gateway that refuses the cell's certificate, or does not serve the cell, ends the
// emission with ErrNotServed.
func TestAgentStopsReportingWhenTheGatewayDoesNotServeTheCell(t *testing.T) {
	for _, code := range []string{cellapi.CodeUnauthenticated, cellapi.CodeForbidden} {
		e := newEnv(t, 1)
		delivered(t, e)
		g := &gateway{statusAnswers: map[string][]error{e.id.EnvironmentUID: {
			&cellapi.RefusalError{StatusCode: http.StatusForbidden, Code: code, Message: "not served"},
		}}}
		if err := newAgent(t, g, nil).Emit(context.Background()); !errors.Is(err, deliveryagent.ErrNotServed) {
			t.Fatalf("%s: Emit = %v, want ErrNotServed", code, err)
		}
	}
}

// blockingReports is the gateway double with a report that waits for release, and a
// signal for every claim.
type blockingReports struct {
	*gateway
	reporting chan struct{} // a report reached the gateway
	release   chan struct{} // the report answers
	claimed   chan struct{} // a claim reached the gateway
}

func (b *blockingReports) ReportStatus(ctx context.Context, st cellapi.Status) error {
	b.reporting <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.gateway.ReportStatus(ctx, st)
}

func (b *blockingReports) Claim(ctx context.Context, batch int32) ([]cellapi.Command, error) {
	select {
	case b.claimed <- struct{}{}:
	case <-ctx.Done():
	}
	return b.gateway.Claim(ctx, batch)
}

// The claim loop and the reporter, run together on one agent as the manager runs them,
// never wait for each other: claims go on while a report hangs at the gateway, and
// reports go on while every claim fails.
func TestClaimsAndReportsDoNotWaitForEachOther(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &blockingReports{
		gateway:   &gateway{claimErr: errLost},
		reporting: make(chan struct{}), release: make(chan struct{}), claimed: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := newAgent(t, nil, func(c *deliveryagent.Config) {
		c.Gateway = g
		c.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	})
	done := make(chan struct{}, 2)
	go func() { _ = a.Start(ctx); done <- struct{}{} }()
	go func() { _ = a.Reporter().Start(ctx); done <- struct{}{} }()
	defer func() {
		cancel()
		<-done
		<-done
	}()

	<-g.reporting // a report hangs at the gateway
	for range 3 {
		<-g.claimed // and the claim loop goes on, every claim failing
	}
	g.release <- struct{}{}
	<-g.reporting // the next report comes while claims still fail
	g.release <- struct{}{}
	<-g.reporting // and a third begins, so the second one was answered
	if got := g.statusesOf(e); len(got) < 2 {
		t.Fatalf("statuses %+v, want two reports while claims fail", got)
	}
}

// failingList fails the reporter's listings of registrations a set number of times.
type failingList struct {
	client.Client
	left int
}

func (f *failingList) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*loopruntimev1.EnvironmentRegistrationList); ok && f.left > 0 {
		f.left--
		return errLost
	}
	return f.Client.List(ctx, list, opts...)
}

// A report that cannot list the registrations backs off like one the gateway refuses,
// and from StatusInterval again once a listing goes through.
func TestReporterBacksOffWhenListingFails(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.Reader = &failingList{Client: agent, left: 2}
		c.PollInterval, c.StatusInterval, c.MaxBackoff = time.Second, 2*time.Second, time.Minute
		c.Sleep = func(_ context.Context, d time.Duration) error {
			if waits = append(waits, d); len(waits) == 3 {
				cancel()
				return context.Canceled
			}
			return nil
		}
	})
	if err := a.Reporter().Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 2 * time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) || len(g.statusesOf(e)) != 1 {
		t.Fatalf("waits %v with statuses %+v, want %v and one status", waits, g.statusesOf(e), want)
	}
}

// The backoff never overflows: an interval past half of what a Duration holds stays the
// wait after every refusal, instead of doubling into a negative one.
func TestReporterBackoffDoesNotOverflow(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	forbidden := &cellapi.RefusalError{StatusCode: http.StatusForbidden, Code: cellapi.CodeForbidden, Message: "not served"}
	g := &gateway{statusAnswers: map[string][]error{e.id.EnvironmentUID: {forbidden, forbidden, forbidden}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	huge := 1300000 * time.Hour
	var waits []time.Duration
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.PollInterval, c.StatusInterval, c.MaxBackoff = time.Second, huge, time.Minute
		c.Sleep = func(_ context.Context, d time.Duration) error {
			if waits = append(waits, d); len(waits) == 3 {
				cancel()
				return context.Canceled
			}
			return nil
		}
	})
	if err := a.Reporter().Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if want := []time.Duration{huge, huge, huge}; fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
}

// With StatusInterval above MaxBackoff, the reporter never waits less than StatusInterval,
// refused or not.
func TestReporterNeverBacksOffBelowStatusInterval(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	forbidden := &cellapi.RefusalError{StatusCode: http.StatusForbidden, Code: cellapi.CodeForbidden, Message: "not served"}
	g := &gateway{statusAnswers: map[string][]error{e.id.EnvironmentUID: {forbidden, forbidden, forbidden}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.PollInterval, c.StatusInterval, c.MaxBackoff = time.Second, 10*time.Second, 3*time.Second
		c.Sleep = func(_ context.Context, d time.Duration) error {
			if waits = append(waits, d); len(waits) == 3 {
				cancel()
				return context.Canceled
			}
			return nil
		}
	})
	if err := a.Reporter().Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	want := []time.Duration{10 * time.Second, 10 * time.Second, 10 * time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
}
