// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// AckAttempt's Write, Read and Accept: the agent writes the command's spec under its own
// ServiceAccount, reads it back from the API server and acknowledges what it read.
func TestAgentWritesReadsBackAndAcknowledges(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	cmd := e.command(1, 1, "snapshot one")
	ack := wantAck(t, e, cmd, roundOn(t, a, g, cmd))
	r := e.release(t)
	if r.Spec.Identity != e.id || r.Spec.Epoch != 1 || r.Spec.Revision != 1 || string(r.Spec.Snapshot) != "snapshot one" {
		t.Fatalf("release spec %+v, want the environment's identity at epoch 1 revision 1 with the command's snapshot", r.Spec)
	}
	if ack.SnapshotDigest != cmd.SnapshotDigest {
		t.Fatalf("acknowledged digest %s, want the command's %s", ack.SnapshotDigest, cmd.SnapshotDigest)
	}
	managers := map[string]bool{}
	for _, f := range r.ManagedFields {
		managers[f.Manager] = true
	}
	if len(managers) != 1 || !managers[deliveryagent.FieldOwner] {
		t.Fatalf("field managers %v, want only %s", managers, deliveryagent.FieldOwner)
	}

	// The next revision raises the release in place.
	next := e.command(1, 2, "snapshot two")
	ack2 := wantAck(t, e, next, roundOn(t, a, g, next))
	if ack2.ResourceUID != ack.ResourceUID || ack2.Generation <= ack.Generation || ack2.SnapshotDigest != next.SnapshotDigest {
		t.Fatalf("second acknowledgement %+v after %+v, want the same resource at a higher generation", ack2, ack)
	}
}

// Rows 2 and 6: the reply's answer is lost, or the agent stops after writing. The same
// reply is sent again while its outcome is unknown; the command claimed again is not
// written again and is acknowledged with the same read-back.
func TestAgentAcknowledgesAgainAfterALostReply(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{answers: []error{errLost, errLost, errLost}}
	a := newAgent(t, g, nil)
	cmd := e.command(1, 1, "snapshot")
	got := roundOn(t, a, g, cmd)
	if len(got) != 3 || got[0] != got[1] || got[1] != got[2] || got[0].route != "acknowledge" {
		t.Fatalf("replies %+v, want the same acknowledgement three times", got)
	}
	written := e.release(t)

	again := cmd
	again.ClaimID = uuidFor(0x1c, commandCounter.Add(1))
	ack := wantAck(t, e, again, roundOn(t, a, g, again))
	if r := e.release(t); r.ResourceVersion != written.ResourceVersion {
		t.Fatalf("the release changed from %s to %s on the second claim", written.ResourceVersion, r.ResourceVersion)
	}
	if ack.ResourceUID != got[0].ack.ResourceUID || ack.Generation != got[0].ack.Generation || ack.SnapshotDigest != got[0].ack.SnapshotDigest {
		t.Fatalf("second acknowledgement %+v, want the read-back of the first %+v", ack, got[0].ack)
	}
}

// Row 8: the cell holds other content under the command's key. The agent does not
// write; it acknowledges what it read, and the outbox blocks the command.
func TestAgentAcknowledgesWhatTheCellHolds(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	held := e.command(1, 3, "held")
	wantAck(t, e, held, roundOn(t, a, g, held))
	other := e.command(1, 3, "other")
	ack := wantAck(t, e, other, roundOn(t, a, g, other))
	if ack.SnapshotDigest != held.SnapshotDigest || string(e.release(t).Spec.Snapshot) != "held" {
		t.Fatalf("acknowledged %s, want the digest of what the cell holds, %s", ack.SnapshotDigest, held.SnapshotDigest)
	}
}

// Row 9: the cell holds a newer key. The agent writes nothing and fails the command.
func TestAgentNeverWritesAnOlderKey(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	newer := e.command(1, 5, "five")
	wantAck(t, e, newer, roundOn(t, a, g, newer))
	before := e.release(t)
	older := e.command(1, 4, "four")
	wantReply(t, roundOn(t, a, g, older), "fail", older, "the cell holds epoch 1 revision 5, above the command's epoch 1 revision 4")
	if r := e.release(t); r.ResourceVersion != before.ResourceVersion {
		t.Fatalf("the release changed for an older command")
	}
}

// The outbox names a tenant by the API's tenant ID ("tn-..."), the registration by a UUID:
// the two never compare equal, and a command is not failed for it. The environment UID is
// unique across tenants in the API and binds the command to its registration.
func TestAgentDeliversWhateverTheTenantIDLooksLike(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	cmd := e.command(1, 1, "snapshot")
	cmd.TenantID = "tn-dout-a"
	wantAck(t, e, cmd, roundOn(t, a, g, cmd))
	if r := e.release(t); r.Spec.Identity != e.id {
		t.Fatalf("release identity %+v, want the registration's %+v", r.Spec.Identity, e.id)
	}
}

// Row 10b: another writer creates the release between the agent's read, which found none,
// and its write. The agent creates only what is absent: it does not write over a release
// it never read, and gives the command back to be read again.
func TestAgentCreatesOnlyARelease(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	w := &writer{Client: agent, before: func() {
		other := e.command(1, 1, "one")
		if err := agent.Create(context.Background(), &loopruntimev1.EnvironmentRelease{
			ObjectMeta: metav1.ObjectMeta{Name: deliveryagent.ReleaseName, Namespace: e.namespace},
			Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: e.id, Epoch: 1, Revision: 1, Snapshot: other.Snapshot},
		}); err != nil {
			t.Errorf("the other writer: %v", err)
		}
	}}
	a := newAgent(t, g, func(c *deliveryagent.Config) { c.Writer = w })
	cmd := e.command(1, 2, "two")
	wantDeferral(t, roundOn(t, a, g, cmd), cmd, deliveryagent.RetryWrite, "changed while it was written")
	if r := e.release(t); r.Spec.Revision != 1 {
		t.Fatalf("release at revision %d, want the other writer's 1", r.Spec.Revision)
	}
}

// Row 10: another writer changes the release between the agent's read and its write
// (an agent that lost the lease, or the new leader). The write is conditional on what
// was read, so it is refused, and the command is given back to be read again.
func TestAgentWritesOnlyOverWhatItRead(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	first := e.command(1, 1, "one")
	wantAck(t, e, first, roundOn(t, a, g, first))
	g2 := &gateway{}
	w := &writer{Client: agent, before: func() {
		r := e.release(t)
		r.Spec.Revision, r.Spec.Snapshot = 2, []byte("two")
		if err := agent.Update(context.Background(), r); err != nil {
			t.Errorf("the other writer: %v", err)
		}
	}}
	late := newAgent(t, g2, func(c *deliveryagent.Config) { c.Writer = w })
	cmd := e.command(1, 3, "three")
	wantDeferral(t, roundOn(t, late, g2, cmd), cmd, deliveryagent.RetryWrite, "changed while it was written")
	if r := e.release(t); r.Spec.Revision != 2 {
		t.Fatalf("release at revision %d, want the other writer's 2", r.Spec.Revision)
	}
}

// A write whose answer is lost may have landed: the read-back decides. Landed, it is
// acknowledged; not landed, the command is given back.
func TestAgentLetsTheReadBackDecideAWriteWithoutAnswer(t *testing.T) {
	timeout := apierrors.NewTimeoutError("the write's answer was lost", 1)
	e := newEnv(t, 1)
	g := &gateway{}
	landed := newAgent(t, g, func(c *deliveryagent.Config) {
		c.Writer = &writer{Client: agent, after: func(error) error { return timeout }}
	})
	cmd := e.command(1, 1, "landed")
	wantAck(t, e, cmd, roundOn(t, landed, g, cmd))

	lost := newAgent(t, g, func(c *deliveryagent.Config) {
		c.Writer = &writer{Client: &dropApply{agent}, after: func(error) error { return timeout }}
	})
	next := e.command(1, 2, "lost")
	wantDeferral(t, roundOn(t, lost, g, next), next, deliveryagent.RetryWrite, "below the command's")
}

// dropApply drops every apply, as a write that never reached the API server.
type dropApply struct{ client.Client }

func (dropApply) Apply(context.Context, runtime.ApplyConfiguration, ...client.ApplyOption) error {
	return nil
}

// The API server's refusals: a refusal of the content fails the command, the admission
// policy's refusal gives it back.
func TestAgentActsOnTheAPIServersRefusal(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	// The registration authorizes epoch 2 before the namespace's parameter does: the
	// admission policy refuses the release for now.
	e.reg.Spec.Epoch = 2
	if err := cell.Admin.Update(context.Background(), e.reg); err != nil {
		t.Fatal(err)
	}
	cmd := e.command(2, 1, "two")
	wantDeferral(t, roundOn(t, a, g, cmd), cmd, deliveryagent.RetryRefused, "forbids the release")
	if r := e.release(t); r != nil {
		t.Fatalf("a release was written: %+v", r.Spec)
	}

	invalid := newAgent(t, g, func(c *deliveryagent.Config) {
		c.Writer = &writer{Client: agent, after: func(error) error {
			return apierrors.NewInvalid(schema.GroupKind{Group: "runtime.getloopscale.com", Kind: "EnvironmentRelease"}, "release", nil)
		}}
	})
	e2 := newEnv(t, 1)
	bad := e2.command(1, 1, "bad")
	wantReply(t, roundOn(t, invalid, g, bad), "fail", bad, "refuses the release")
}

// What the cell's registration says about a command: where its release goes, for which
// tenant and epoch.
func TestAgentFollowsTheCellsRegistration(t *testing.T) {
	g := &gateway{}
	a := newAgent(t, g, nil)
	ctx := context.Background()

	unknown := newEnv(t, 1)
	stranger := unknown.command(1, 1, "x")
	stranger.EnvironmentUID = uuidFor(0x0c, 999999)
	wantDeferral(t, roundOn(t, a, g, stranger), stranger, deliveryagent.RetryNotRegistered, "is not registered in cell cell-0")

	otherCell := newEnv(t, 1)
	otherCell.reg.Spec.CellID = "cell-1"
	if err := cell.Admin.Update(ctx, otherCell.reg); err != nil {
		t.Fatal(err)
	}
	cmd := otherCell.command(1, 1, "x")
	wantDeferral(t, roundOn(t, a, g, cmd), cmd, deliveryagent.RetryNotRegistered, "is not registered in cell cell-0")

	ahead := newEnv(t, 1)
	cmd = ahead.command(2, 1, "x")
	wantDeferral(t, roundOn(t, a, g, cmd), cmd, deliveryagent.RetryNotRegistered, "authorizes epoch 1 so far")

	behind := newEnv(t, 2)
	cmd = behind.command(1, 1, "x")
	wantReply(t, roundOn(t, a, g, cmd), "fail", cmd, "the cell authorizes epoch 2")

	deleted := newEnv(t, 1)
	deleted.reg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	if err := cell.Admin.Update(ctx, deleted.reg); err != nil {
		t.Fatal(err)
	}
	cmd = deleted.command(1, 1, "x")
	wantReply(t, roundOn(t, a, g, cmd), "fail", cmd, "deleted in the cell up to epoch 1")

	noApp := newEnv(t, 1)
	noApp.reg.Spec.Namespaces[0].Role = loopruntimev1.NamespaceRoleRun
	if err := cell.Admin.Update(ctx, noApp.reg); err != nil {
		t.Fatal(err)
	}
	cmd = noApp.command(1, 1, "x")
	wantDeferral(t, roundOn(t, a, g, cmd), cmd, deliveryagent.RetryNotRegistered, "has 0 App namespaces")

	twice := newEnv(t, 1)
	copyReg := twice.reg.DeepCopy()
	copyReg.ObjectMeta = metav1.ObjectMeta{Name: twice.namespace + "-copy", Namespace: twice.reg.Namespace}
	mustCreate(t, copyReg)
	t.Cleanup(func() { _ = cell.Admin.Delete(ctx, copyReg) })
	cmd = twice.command(1, 1, "x")
	wantDeferral(t, roundOn(t, a, g, cmd), cmd, deliveryagent.RetryNotRegistered, "has 2 registrations in cell cell-0")

	for _, e := range []*env{unknown, otherCell, ahead, behind, deleted, noApp, twice} {
		if r := e.release(t); r != nil {
			t.Fatalf("a release was written in %s", e.namespace)
		}
	}
}

// A command whose snapshot does not match its digest fails; a kind the agent does not
// carry is given back for the longest delay.
func TestAgentRefusesACommandItCannotCarry(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	cmd := e.command(1, 1, "snapshot")
	cmd.SnapshotDigest = digest([]byte("another"))
	wantReply(t, roundOn(t, a, g, cmd), "fail", cmd, "does not match its digest")

	retire := e.command(1, 1, "snapshot")
	retire.Kind = cellapi.CommandRetire
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryUnsupported, `not "retire"`)
	if r := e.release(t); r != nil {
		t.Fatalf("a release was written: %+v", r.Spec)
	}
}

// The gateway's answers: a refusal of one reply does not stop the round; a refusal of the
// cell itself does, and the commands after it get no reply.
func TestAgentActsOnTheGatewaysAnswers(t *testing.T) {
	e1, e2, e3 := newEnv(t, 1), newEnv(t, 1), newEnv(t, 1)
	refusal := func(code string) error { return &cellapi.RefusalError{StatusCode: 409, Code: code} }
	g := &gateway{answers: []error{refusal(cellapi.CodeClaimNotCurrent), refusal(cellapi.CodeUIDRetired)}}
	a := newAgent(t, g, nil)
	c1, c2, c3 := e1.command(1, 1, "a"), e2.command(1, 1, "b"), e3.command(1, 1, "c")
	got := roundOn(t, a, g, c1, c2, c3)
	if len(got) != 3 || got[0].id != c1.ID || got[1].id != c2.ID || got[2].id != c3.ID {
		t.Fatalf("replies %+v, want one per command", got)
	}

	e4, e5 := newEnv(t, 1), newEnv(t, 1)
	g.mu.Lock()
	g.answers = []error{refusal(cellapi.CodeForbidden)}
	g.batches = append(g.batches, []cellapi.Command{e4.command(1, 1, "d"), e5.command(1, 1, "e")})
	g.mu.Unlock()
	before := len(g.replies())
	n, err := a.Round(context.Background())
	if !errors.Is(err, deliveryagent.ErrNotServed) || n != 2 || len(g.replies())-before != 1 {
		t.Fatalf("Round = %d, %v with %d replies, want ErrNotServed after the first reply", n, err, len(g.replies())-before)
	}

	g.mu.Lock()
	g.claimErr = refusal(cellapi.CodeUnauthenticated)
	g.mu.Unlock()
	if _, err := a.Round(context.Background()); !errors.Is(err, deliveryagent.ErrNotServed) {
		t.Fatalf("Round with the certificate refused = %v, want ErrNotServed", err)
	}
}

// Start claims again at once after a full batch, waits the poll interval after a short
// one, backs off after failures up to the bound and from the start again after a success,
// and stops with its context.
func TestAgentPacesItsClaims(t *testing.T) {
	g := &gateway{}
	var waits []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := newEnv(t, 1)
	full := []cellapi.Command{e.command(1, 1, "a")}
	g.batches = [][]cellapi.Command{full, nil}
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.Batch, c.PollInterval, c.MaxBackoff = 1, time.Second, 3*time.Second
		c.Sleep = func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			setErr := func(err error) {
				g.mu.Lock()
				g.claimErr = err
				g.mu.Unlock()
			}
			switch len(waits) {
			case 2, 6:
				setErr(errLost)
			case 5:
				setErr(nil)
			case 7:
				cancel()
				return context.Canceled
			}
			return nil
		}
	})
	if err := a.Start(ctx); err != nil {
		t.Fatalf("Start = %v", err)
	}
	// A full batch, a short one, three failures up to the bound, a success, and a failure
	// that backs off from the start again.
	want := []time.Duration{0, time.Second, time.Second, 2 * time.Second, 3 * time.Second, time.Second, time.Second}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
}

func TestNewRefusesAConfigurationItCannotRun(t *testing.T) {
	ok := deliveryagent.Config{
		CellID: cellID, PlatformNamespace: "p", Gateway: &gateway{}, Reader: agent, Writer: agent,
		Batch: 1, PollInterval: time.Second, MaxBackoff: time.Second, ReplyAttempts: 1, StatusInterval: time.Second,
	}
	if _, err := deliveryagent.New(ok); err != nil {
		t.Fatalf("New = %v", err)
	}
	for name, mutate := range map[string]func(*deliveryagent.Config){
		"no cell":          func(c *deliveryagent.Config) { c.CellID = "" },
		"no namespace":     func(c *deliveryagent.Config) { c.PlatformNamespace = "" },
		"no gateway":       func(c *deliveryagent.Config) { c.Gateway = nil },
		"no reader":        func(c *deliveryagent.Config) { c.Reader = nil },
		"no writer":        func(c *deliveryagent.Config) { c.Writer = nil },
		"no batch":         func(c *deliveryagent.Config) { c.Batch = 0 },
		"no poll interval": func(c *deliveryagent.Config) { c.PollInterval = 0 },
		"short backoff":    func(c *deliveryagent.Config) { c.MaxBackoff = time.Millisecond },
		"no reply":         func(c *deliveryagent.Config) { c.ReplyAttempts = 0 },
		"no status pause":  func(c *deliveryagent.Config) { c.StatusInterval = 0 },
	} {
		cfg := ok
		mutate(&cfg)
		if _, err := deliveryagent.New(cfg); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

// StatusBinding ReadRecord and CreateRecord: the acknowledgement carries the environment's
// status record, read back after the claim. The first command creates it, at sequence 1,
// which no status carries; later ones read the same record and leave its count alone.
func TestAgentAcknowledgesTheRecordItReadBack(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	first := e.command(1, 1, "one")
	ack := wantAck(t, e, first, roundOn(t, a, g, first))
	rec := e.statusRecord(t)
	if rec.Spec.Sequence != 1 || rec.Spec.EnvironmentUID != e.id.EnvironmentUID || rec.Spec.CellID != cellID {
		t.Fatalf("record %+v, want the environment's in cell %s at sequence 1", rec.Spec, cellID)
	}
	next := e.command(1, 2, "two")
	ack2 := wantAck(t, e, next, roundOn(t, a, g, next))
	if ack2.RecordUID != ack.RecordUID || e.statusRecord(t).Spec.Sequence != 1 {
		t.Fatalf("second acknowledgement under record %s with sequence %d, want record %s at 1", ack2.RecordUID, e.statusRecord(t).Spec.Sequence, ack.RecordUID)
	}

	// The record was deleted: the next command creates another, and its acknowledgement
	// names the new UID.
	if err := cell.Admin.Delete(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	third := e.command(1, 3, "three")
	ack3 := wantAck(t, e, third, roundOn(t, a, g, third))
	if ack3.RecordUID == ack.RecordUID || ack3.ResourceUID != ack.ResourceUID {
		t.Fatalf("acknowledgement after the record was deleted %+v, want a new record under the same release %s", ack3, ack.ResourceUID)
	}
}

// StatusBinding's rebind: the agent writes no release, reads back the release and the record
// after the claim, and acknowledges what it read. A rebind finds no release to bind when
// there is none, and gives the command back without creating one.
// A rebind binds identities only and is acknowledged in any epoch (StatusBinding.tla,
// CheckRebindAnyEpoch): under a tombstone, and after the registration moved to a later
// epoch. Refused like an apply, the status of
// every new record would issue another rebind refused the same way, without end.
func TestAgentAcknowledgesARebindInAnyEpoch(t *testing.T) {
	for name, change := range map[string]func(*loopruntimev1.EnvironmentRegistrationSpec){
		"under a tombstone": func(s *loopruntimev1.EnvironmentRegistrationSpec) {
			s.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
		},
		"after the registration moved on": func(s *loopruntimev1.EnvironmentRegistrationSpec) { s.Epoch = 2 },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, 1)
			g := &gateway{}
			a := newAgent(t, g, nil)
			apply := e.command(1, 1, "one")
			first := wantAck(t, e, apply, roundOn(t, a, g, apply))
			if err := cell.Admin.Delete(context.Background(), e.statusRecord(t)); err != nil {
				t.Fatal(err)
			}
			updateRegistration(t, e, change)
			rebind := e.command(1, 1, "one")
			rebind.Kind = cellapi.CommandRebind
			ack := wantAck(t, e, rebind, roundOn(t, a, g, rebind))
			if ack.ResourceUID != first.ResourceUID || ack.RecordUID == first.RecordUID {
				t.Fatalf("rebind acknowledged %+v after %+v, want the same release under the new record", ack, first)
			}
		})
	}
}

// A rebind binds only a release of its own epoch, the epoch of the key the API last
// acknowledged (StatusBinding.tla, CheckRebindReadEpoch). Between the status that issued
// it and its claim, the registration can move on and the release be written again at
// an epoch the API never placed in this cell; the agent gives the rebind back instead of
// binding that release, and it waits for the apply that supersedes it.
func TestAgentRebindsOnlyAReleaseOfItsEpoch(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	first := e.command(1, 1, "one")
	wantAck(t, e, first, roundOn(t, a, g, first))
	updateRegistration(t, e, func(s *loopruntimev1.EnvironmentRegistrationSpec) { s.Epoch = 2 })
	var ns corev1.Namespace
	if err := cell.Admin.Get(context.Background(), client.ObjectKey{Name: e.namespace}, &ns); err != nil {
		t.Fatal(err)
	}
	e.setParameter(t, string(ns.UID), 2)
	// The release of epoch 1 is deleted and one of epoch 2 written in its place.
	if err := cell.Admin.Delete(context.Background(), e.release(t)); err != nil {
		t.Fatal(err)
	}
	moved := e.command(2, 1, "two")
	wantAck(t, e, moved, roundOn(t, a, g, moved))
	if err := cell.Admin.Delete(context.Background(), e.statusRecord(t)); err != nil {
		t.Fatal(err)
	}
	rebind := e.command(1, 1, "one")
	rebind.Kind = cellapi.CommandRebind
	wantDeferral(t, roundOn(t, a, g, rebind), rebind, deliveryagent.RetryWrite, "epoch 2")
}

func TestAgentRebindsWithoutWritingTheRelease(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	apply := e.command(1, 1, "one")
	first := wantAck(t, e, apply, roundOn(t, a, g, apply))
	written := e.release(t)
	if err := cell.Admin.Delete(context.Background(), e.statusRecord(t)); err != nil {
		t.Fatal(err)
	}

	rebind := e.command(1, 1, "one")
	rebind.Kind = cellapi.CommandRebind
	ack := wantAck(t, e, rebind, roundOn(t, a, g, rebind))
	if r := e.release(t); r.ResourceVersion != written.ResourceVersion {
		t.Fatalf("the rebind changed the release from %s to %s", written.ResourceVersion, r.ResourceVersion)
	}
	if ack.ResourceUID != first.ResourceUID || ack.RecordUID == first.RecordUID || ack.SnapshotDigest != apply.SnapshotDigest {
		t.Fatalf("rebind acknowledged %+v after %+v, want the same release under a new record", ack, first)
	}

	// The release moved on to revision 2 and the rebind carries revision 1, the key last
	// acknowledged: a rebind binds identities, so it acknowledges the release it finds.
	newer := e.command(1, 2, "two")
	wantAck(t, e, newer, roundOn(t, a, g, newer))
	old := e.command(1, 1, "one")
	old.Kind = cellapi.CommandRebind
	moved := wantAck(t, e, old, roundOn(t, a, g, old))
	if moved.SnapshotDigest != newer.SnapshotDigest || moved.ResourceUID != first.ResourceUID {
		t.Fatalf("rebind of revision 1 acknowledged %+v, want the release at revision 2 (digest %s)", moved, newer.SnapshotDigest)
	}

	none := newEnv(t, 1)
	lost := none.command(1, 1, "one")
	lost.Kind = cellapi.CommandRebind
	wantDeferral(t, roundOn(t, a, g, lost), lost, deliveryagent.RetryWrite, "not there")
	if r := none.release(t); r != nil {
		t.Fatalf("a rebind created a release: %+v", r.Spec)
	}
}

// A record under the environment's name that counts for another cell is not this cell's:
// the agent gives the command back for the delay of a refusal and replies with no record.
func TestAgentRefusesAStatusRecordOfAnotherCell(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	a := newAgent(t, g, nil)
	mustCreate(t, &loopruntimev1.EnvironmentStatusRecord{
		ObjectMeta: metav1.ObjectMeta{Namespace: celltest.PlatformNamespace, Name: e.id.EnvironmentUID},
		Spec:       loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: e.id.EnvironmentUID, CellID: "cell-9", Sequence: 1},
	})
	cmd := e.command(1, 1, "one")
	wantDeferral(t, roundOn(t, a, g, cmd), cmd, deliveryagent.RetryRefused, "not this cell's")
}

// foreignReader reads as the agent does, and hands back every release as if it named
// another environment: the namespace changed hands between the registration's read and
// the release's.
type foreignReader struct {
	client.Reader
	environmentUID string
}

func (r foreignReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if rel, ok := obj.(*loopruntimev1.EnvironmentRelease); ok && err == nil {
		rel.Spec.Identity.EnvironmentUID = r.environmentUID
	}
	return err
}

// The agent acknowledges only a release that names the command's environment, the one its
// registration names: a release of another environment found in the namespace is not this
// environment's to bind, for a rebind as for an apply.
func TestAgentAcknowledgesOnlyTheEnvironmentsRelease(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	first := e.command(1, 1, "one")
	wantAck(t, e, first, roundOn(t, newAgent(t, g, nil), g, first))
	other := "0f000000-0000-4000-8000-000000000099"
	a := newAgent(t, g, func(c *deliveryagent.Config) { c.Reader = foreignReader{Reader: agent, environmentUID: other} })
	rebind := e.command(1, 1, "one")
	rebind.Kind = cellapi.CommandRebind
	wantDeferral(t, roundOn(t, a, g, rebind), rebind, deliveryagent.RetryWrite, "is environment "+other+"'s")
	again := e.command(1, 1, "one")
	wantDeferral(t, roundOn(t, a, g, again), again, deliveryagent.RetryWrite, "is environment "+other+"'s")
}

// Both reads an acknowledgement carries are taken under the attempt that sends it: after
// an attempt whose acknowledgement was lost, the release and the record are replaced, and
// the next attempt of the same command reads both again and acknowledges the new pair.
func TestAgentReadsBothBackUnderEachAttempt(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{answers: []error{errLost, errLost, errLost}}
	a := newAgent(t, g, nil)
	first := e.command(1, 1, "one")
	calls := roundOn(t, a, g, first)
	if len(calls) != 3 {
		t.Fatalf("first attempt replied %+v, want its acknowledgement sent three times", calls)
	}
	for _, c := range calls {
		if c.route != "acknowledge" || c.ack != calls[0].ack {
			t.Fatalf("first attempt replied %+v, want the same acknowledgement each time", calls)
		}
	}
	before := calls[0].ack
	if err := cell.Admin.Delete(context.Background(), e.release(t)); err != nil {
		t.Fatal(err)
	}
	if err := cell.Admin.Delete(context.Background(), e.statusRecord(t)); err != nil {
		t.Fatal(err)
	}
	// The same command, claimed again: a new attempt.
	next := first
	next.ClaimID = uuidFor(0x1c, commandCounter.Add(1))
	after := wantAck(t, e, next, roundOn(t, a, g, next))
	if after.ResourceUID == before.ResourceUID || after.RecordUID == before.RecordUID {
		t.Fatalf("second attempt acknowledged %+v after %+v, want both UIDs read again", after, before)
	}
}

// Another agent creates the record between this agent's read that found none and its
// create: the create fails, and the agent acknowledges the record the API server holds.
func TestAgentAcknowledgesTheRecordAnotherAgentCreated(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	var winner *loopruntimev1.EnvironmentStatusRecord
	var lost error
	w := &recordRace{Client: agent, race: func() {
		winner = &loopruntimev1.EnvironmentStatusRecord{
			ObjectMeta: metav1.ObjectMeta{Namespace: celltest.PlatformNamespace, Name: e.id.EnvironmentUID},
			Spec:       loopruntimev1.EnvironmentStatusRecordSpec{EnvironmentUID: e.id.EnvironmentUID, CellID: cellID, Sequence: 1},
		}
		if err := agent.Create(context.Background(), winner); err != nil {
			t.Errorf("the other agent's create: %v", err)
		}
	}, result: &lost}
	a := newAgent(t, g, func(c *deliveryagent.Config) { c.Writer = w })
	cmd := e.command(1, 1, "one")
	ack := wantAck(t, e, cmd, roundOn(t, a, g, cmd))
	if winner == nil || !apierrors.IsAlreadyExists(lost) {
		t.Fatalf("the agent's create of the record answered %v with the other agent's %v, want AlreadyExists", lost, winner)
	}
	if ack.RecordUID != string(winner.UID) {
		t.Fatalf("acknowledged record %s, want the other agent's %s", ack.RecordUID, winner.UID)
	}
}

// recordRace lets another agent create the status record just before this agent's create
// of it, after this agent read none, and keeps the answer this agent's create got.
type recordRace struct {
	client.Client
	race   func()
	result *error
}

func (w *recordRace) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*loopruntimev1.EnvironmentStatusRecord); !ok {
		return w.Client.Create(ctx, obj, opts...)
	}
	w.race()
	err := w.Client.Create(ctx, obj, opts...)
	*w.result = err
	return err
}

// An apply the registration approved when the agent took it, and that a tombstone
// recorded right after leaves without authority (StatusBinding.tla: Target, then
// WriteRefused and a new Claim, or WriteFailed, or AgentWrite). The tenant controller derives no
// parameter from a tombstoned registration (EnvironmentRegistration.ParameterFor), so
// once the parameter is gone the admission policy refuses the write and the apply ends
// failed: at once today, or, given back with RetryRefused, on the next claim, which
// reads the registration again and fails it on the tombstone. While the parameter is
// still there the write is admitted and acknowledged. Neither order leaves the command
// held without an outcome.
func TestAgentEndsAnApplyTombstonedAfterItWasApproved(t *testing.T) {
	for name, tc := range map[string]struct {
		dropParameter bool
		check         func(t *testing.T, e *env, a *deliveryagent.Agent, g *gateway, cmd cellapi.Command, first []call)
	}{
		"the parameter is gone": {dropParameter: true, check: func(t *testing.T, e *env, a *deliveryagent.Agent, g *gateway, cmd cellapi.Command, first []call) {
			if r := e.release(t); r == nil || r.Spec.Epoch != 1 {
				t.Fatalf("release %+v after a refused write, want the release of epoch 1 left as it was", r)
			}
			if len(first) == 1 && first[0].route == "fail" {
				// The API server answers a missing parameter with 422 Invalid, which the
				// agent takes for a refusal of the content and fails at once (#1245).
				wantReply(t, first, "fail", cmd, "refuses the release")
				return
			}
			wantDeferral(t, first, cmd, deliveryagent.RetryRefused, "forbids the release")
			again := cmd
			again.ClaimID = uuidFor(0x1c, commandCounter.Add(1))
			wantReply(t, roundOn(t, a, g, again), "fail", again, "deleted in the cell up to epoch 2")
		}},
		"the parameter is still there": {check: func(t *testing.T, e *env, a *deliveryagent.Agent, g *gateway, cmd cellapi.Command, first []call) {
			wantAck(t, e, cmd, first)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, 1)
			g := &gateway{}
			plain := newAgent(t, g, nil)
			first := e.command(1, 1, "one")
			wantAck(t, e, first, roundOn(t, plain, g, first))
			updateRegistration(t, e, func(s *loopruntimev1.EnvironmentRegistrationSpec) { s.Epoch = 2 })
			var ns corev1.Namespace
			if err := cell.Admin.Get(context.Background(), client.ObjectKey{Name: e.namespace}, &ns); err != nil {
				t.Fatal(err)
			}
			e.setParameter(t, string(ns.UID), 2)

			// The tombstone lands after Agent.target approved the apply, before its write.
			var once sync.Once
			w := &writer{Client: agent, before: func() {
				once.Do(func() {
					updateRegistration(t, e, func(s *loopruntimev1.EnvironmentRegistrationSpec) {
						s.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 2}
					})
					if tc.dropParameter {
						p := &loopruntimev1.CellEnvironment{ObjectMeta: metav1.ObjectMeta{
							Namespace: e.namespace, Name: loopruntimev1.CellEnvironmentParameterName}}
						if err := cell.Admin.Delete(context.Background(), p); err != nil {
							t.Error(err)
						}
					}
				})
			}}
			a := newAgent(t, g, func(c *deliveryagent.Config) { c.Writer = w })
			cmd := e.command(2, 2, "two")
			tc.check(t, e, a, g, cmd, roundOn(t, a, g, cmd))
		})
	}
}
