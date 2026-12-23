// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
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
// generation, digest and Ready condition.
func TestAgentReportsWhatItObservesUnderAReservedSequence(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	setReady(t, e, metav1.ConditionTrue, e.release(t).Generation)
	g := &gateway{}
	emit(t, newAgent(t, g, nil))

	r, rec := e.release(t), e.statusRecord(t)
	got := g.statusesOf(e)
	want := cellapi.Status{
		EnvironmentUID: e.id.EnvironmentUID, ResourceUID: string(r.UID), RecordUID: string(rec.UID), Seq: 2,
		PlacementEpoch: 1, Revision: 1, Generation: r.Generation, ObservedGeneration: r.Generation, Ready: true,
		SnapshotDigest: digest(r.Spec.Snapshot),
	}
	if len(got) != 1 || got[0] != want || rec.Spec.Sequence != 2 {
		t.Fatalf("statuses %+v with the record at %d, want one %+v at sequence 2", got, rec.Spec.Sequence, want)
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

// Start reports after a round once StatusInterval has passed since the last report: with
// rounds a second apart and a three second interval, seven rounds report three times.
func TestAgentStartReportsEveryStatusInterval(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	rounds := 0
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.PollInterval, c.StatusInterval = time.Second, 3*time.Second
		c.Now = func() time.Time { return now }
		c.Sleep = func(_ context.Context, d time.Duration) error {
			if rounds++; rounds == 7 {
				cancel()
				return context.Canceled
			}
			now = now.Add(d)
			return nil
		}
	})
	if err := a.Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if got := g.statusesOf(e); len(got) != 3 {
		t.Fatalf("%d statuses over seven rounds, want three: %+v", len(got), got)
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

// Validate: the release changes after the agent observed it and before the reservation
// landed. The status is not sent; the sequence is a gap, and the next emission reports the
// new observation under the next sequence.
func TestAgentSendsNothingWhenTheReleaseChangedWhileItReserved(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{}
	hook := &reserveHook{Client: agent}
	hook.after = func() {
		hook.after = nil
		setReady(t, e, metav1.ConditionTrue, e.release(t).Generation)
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

// foreignReads returns every release read in the namespace as another environment's.
type foreignReads struct {
	client.Client
	namespace string
}

func (r foreignReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Client.Get(ctx, key, obj, opts...)
	if rel, ok := obj.(*loopruntimev1.EnvironmentRelease); ok && err == nil && key.Namespace == r.namespace {
		rel.Spec.Identity.EnvironmentUID = uuidFor(0x0f, 1)
	}
	return err
}

// What is not the environment's to report is not reported: an environment with no
// release, one registered in another cell, and a release that names another environment.
// An environment that cannot be reported does not keep the others from being reported.
func TestAgentReportsOnlyTheReleasesOfItsEnvironments(t *testing.T) {
	bare := newEnv(t, 1)
	elsewhere := newEnv(t, 1)
	delivered(t, elsewhere)
	elsewhere.reg.Spec.CellID = "cell-1"
	if err := cell.Admin.Update(context.Background(), elsewhere.reg); err != nil {
		t.Fatal(err)
	}
	foreign := newEnv(t, 1)
	delivered(t, foreign)
	fine := newEnv(t, 1)
	delivered(t, fine)
	g := &gateway{}
	emit(t, newAgent(t, g, func(c *deliveryagent.Config) {
		c.Reader = foreignReads{Client: agent, namespace: foreign.namespace}
	}))
	for name, e := range map[string]*env{"no release": bare, "another cell": elsewhere, "another environment": foreign} {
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

// A gateway that refuses the cell's certificate ends the emission with ErrNotServed.
func TestAgentStopsReportingWhenTheGatewayDoesNotServeTheCell(t *testing.T) {
	e := newEnv(t, 1)
	delivered(t, e)
	g := &gateway{statusAnswers: map[string][]error{e.id.EnvironmentUID: {
		&cellapi.RefusalError{StatusCode: http.StatusForbidden, Code: cellapi.CodeForbidden, Message: "not served"},
	}}}
	if err := newAgent(t, g, nil).Emit(context.Background()); !errors.Is(err, deliveryagent.ErrNotServed) {
		t.Fatalf("Emit = %v, want ErrNotServed", err)
	}
}
