// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (g *gateway) Retired(_ context.Context, id string, r cellapi.Retirement) error {
	return g.answer(call{route: "retired", id: id, retired: r})
}

// retirer is a double of what ends an environment in the cell. It records each retirement it
// is asked for and keeps the key of the last one as the retirement under way, whatever that
// key is, so an agent that asks with an older key lowers it.
type retirer struct {
	mu     sync.Mutex
	done   bool
	err    error
	marked map[string]deliveryagent.Key
	calls  []deliveryagent.Retirement
}

func (r *retirer) Retiring(_ context.Context, environmentUID string) (deliveryagent.Key, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.marked[environmentUID]
	return k, ok, nil
}

func (r *retirer) Retire(_ context.Context, req deliveryagent.Retirement) (bool, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, req)
	if r.err != nil {
		return false, "", r.err
	}
	if r.marked == nil {
		r.marked = map[string]deliveryagent.Key{}
	}
	r.marked[req.Identity.EnvironmentUID] = req.Key
	return r.done, "the environment's namespace is still in the cell", nil
}

func (r *retirer) asked() []deliveryagent.Retirement {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]deliveryagent.Retirement(nil), r.calls...)
}

func (r *retirer) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = true
}

func withRetirer(r deliveryagent.Retirer) func(*deliveryagent.Config) {
	return func(c *deliveryagent.Config) { c.Retirer = r }
}

// retirement is the retire command the outbox sends a cell at the deletion's key.
func (e *env) retirement(epoch, revision int64) cellapi.Command {
	cmd := e.command(epoch, revision, "")
	cmd.Kind = cellapi.CommandRetire
	cmd.OperationKind = "delete"
	cmd.Snapshot, cmd.SnapshotDigest = nil, ""
	return cmd
}

// tombstone records, as core does, the deletion of the environment up to the key (epoch, revision).
func (e *env) tombstone(t *testing.T, epoch, revision int64) {
	t.Helper()
	if err := registry.Get(context.Background(), client.ObjectKeyFromObject(e.reg), e.reg); err != nil {
		t.Fatal(err)
	}
	e.reg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: epoch, DeletedAtRevision: revision}
	if err := registry.Update(context.Background(), e.reg); err != nil {
		t.Fatal(err)
	}
}

// wantRetired checks that the only reply confirms cmd's retirement under its claim.
func wantRetired(t *testing.T, got []call, cmd cellapi.Command) {
	t.Helper()
	if len(got) != 1 || got[0].route != "retired" || got[0].id != cmd.ID || got[0].retired.ClaimID != cmd.ClaimID {
		t.Fatalf("replies %+v, want one confirmation of the retirement %s under claim %s", got, cmd.ID, cmd.ClaimID)
	}
}

// A closed environment, a preview among them: the agent asks the cell to retire it at the
// deletion's key, with the namespaces its registration authorizes, and confirms the
// retirement only once the cell says the environment is gone. Until then it gives the command
// back. The same retirement claimed again, after a lost reply or a second close, is confirmed
// again with nothing written.
func TestAgentConfirmsARetirementOnlyOnceTheCellRetiredTheEnvironment(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	r := &retirer{}
	a := newAgent(t, g, withRetirer(r))
	apply := e.command(1, 1, "snapshot one")
	held := wantAck(t, e, apply, roundOn(t, a, g, apply))
	e.tombstone(t, 1, 2)

	retire := e.retirement(1, 2)
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "namespace is still in the cell")
	asked := r.asked()
	if len(asked) != 1 || asked[0].Key != (deliveryagent.Key{Epoch: 1, Revision: 2}) || asked[0].Identity != e.id ||
		len(asked[0].Namespaces) != 1 || asked[0].Namespaces[0] != e.reg.Spec.Namespaces[0] {
		t.Fatalf("the cell was asked %+v, want one retirement of %s at epoch 1 revision 2 in its registered namespace", asked, e.id.EnvironmentUID)
	}

	r.finish()
	wantRetired(t, roundOn(t, a, g, retire), retire)
	wantRetired(t, roundOn(t, a, g, retire), retire)
	if rel := e.release(t); rel == nil || string(rel.UID) != held.ResourceUID || rel.Spec.Revision != 1 {
		t.Fatalf("the agent changed the release while retiring: %+v", rel)
	}
}

// A lost confirmation is sent again under the same claim.
func TestAgentSendsALostConfirmationAgain(t *testing.T) {
	e := newEnv(t, 1)
	e.tombstone(t, 1, 1)
	g := &gateway{answers: []error{errLost}}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	retire := e.retirement(1, 1)
	got := roundOn(t, a, g, retire)
	if len(got) != 2 || got[0].route != "retired" || got[1].route != "retired" || got[1].retired.ClaimID != retire.ClaimID {
		t.Fatalf("replies %+v, want the confirmation sent twice", got)
	}
}

// A retirement is taken only at a key newer than the release the cell holds. A retire whose
// key is not newer is given back, and the cell is never asked to retire the newer release.
func TestAgentNeverRetiresAReleaseAtOrAboveTheRetirementsKey(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	apply := e.command(1, 3, "snapshot three")
	wantAck(t, e, apply, roundOn(t, a, g, apply))
	e.tombstone(t, 1, 9)

	for _, rev := range []int64{2, 3} {
		retire := e.retirement(1, rev)
		wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "not older than the retirement")
	}
	if asked := r.asked(); len(asked) != 0 {
		t.Fatalf("the cell was asked to retire %+v over a release at revision 3", asked)
	}
	if rel := e.release(t); rel == nil || rel.Spec.Revision != 3 {
		t.Fatalf("release %+v, want revision 3 untouched", rel)
	}
}

// A retirement under way is never taken back to an older key: the cell holds (2,1); the
// deletion's retire at (2,3) is under way; a retire sent earlier at (2,2) comes again. It is
// given back and the retirement under way stays at (2,3), so the cell never retires below the
// deletion.
func TestAgentNeverRetiresBelowTheRetirementUnderWay(t *testing.T) {
	e := newEnv(t, 2)
	g := &gateway{}
	r := &retirer{}
	a := newAgent(t, g, withRetirer(r))
	apply := e.command(2, 1, "snapshot one")
	wantAck(t, e, apply, roundOn(t, a, g, apply))
	e.tombstone(t, 2, 3)

	deletion := e.retirement(2, 3)
	wantDeferral(t, roundOn(t, a, g, deletion), deletion, deliveryagent.RetryWrite, "namespace is still in the cell")
	stale := e.retirement(2, 2)
	wantDeferral(t, roundOn(t, a, g, stale), stale, deliveryagent.RetryWrite, "older than the retirement under way")
	if asked := r.asked(); len(asked) != 1 || asked[0].Key != (deliveryagent.Key{Epoch: 2, Revision: 3}) {
		t.Fatalf("the cell was asked %+v, want only the retirement at epoch 2 revision 3", asked)
	}
	if k, _, _ := r.Retiring(context.Background(), e.id.EnvironmentUID); k != (deliveryagent.Key{Epoch: 2, Revision: 3}) {
		t.Fatalf("the retirement under way is at %+v, want epoch 2 revision 3", k)
	}
	r.finish()
	wantRetired(t, roundOn(t, a, g, deletion), deletion)
}

// A retirement below the registration's epoch is not current: the cell authorizes a newer
// placement, so the outbox holds a newer command. It is never failed (the outbox refuses it,
// LD043): it is given back, and the cell is not asked.
func TestAgentNeverRetiresBelowTheEpochTheCellAuthorizes(t *testing.T) {
	e := newEnv(t, 2)
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	older := e.retirement(1, 5)
	wantDeferral(t, roundOn(t, a, g, older), older, deliveryagent.RetryNotRegistered, "the cell authorizes epoch 2")
	if asked := r.asked(); len(asked) != 0 {
		t.Fatalf("the cell was asked %+v for an epoch it no longer authorizes", asked)
	}
}

// CheckRetireAhead in DeliveryProtocol (without-retire-ahead.cfg): the tenant controller
// registers only the cell that serves, so a cell the environment moved out of keeps the
// registration of the epoch it served in. The move's retire and the deletion's retire carry
// the newer epoch, and the cell takes them at that key: refused, the deletion would wait for
// that cell for ever.
func TestAgentRetiresACellTheEnvironmentMovedOutOf(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	apply := e.command(1, 1, "snapshot one")
	wantAck(t, e, apply, roundOn(t, a, g, apply))
	e.tombstone(t, 2, 3)

	deletion := e.retirement(2, 3)
	wantRetired(t, roundOn(t, a, g, deletion), deletion)
	asked := r.asked()
	if len(asked) != 1 || asked[0].Key != (deliveryagent.Key{Epoch: 2, Revision: 3}) || asked[0].Identity != e.id {
		t.Fatalf("the cell was asked %+v, want one retirement of %s at epoch 2 revision 3", asked, e.id.EnvironmentUID)
	}
}

// A retirement of an environment the cell never held asks the cell to retire it all the same,
// so the registration and namespace go too, and confirms once that is done.
func TestAgentConfirmsTheRetirementOfAnEnvironmentItNeverHeld(t *testing.T) {
	e := newEnv(t, 1)
	e.tombstone(t, 1, 1)
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	retire := e.retirement(1, 1)
	wantRetired(t, roundOn(t, a, g, retire), retire)
	if rel := e.release(t); rel != nil {
		t.Fatalf("a retirement wrote a release: %+v", rel.Spec)
	}
}

// A retirement the cell fails to take is given back, never confirmed and never failed.
func TestAgentGivesBackARetirementTheCellCouldNotTake(t *testing.T) {
	e := newEnv(t, 1)
	e.tombstone(t, 1, 1)
	g := &gateway{}
	r := &retirer{err: errors.New("the record cannot be read")}
	a := newAgent(t, g, withRetirer(r))
	retire := e.retirement(1, 1)
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "the record cannot be read")
}

// A release in the namespace that names another environment is not this environment's to
// compare with or to retire: the namespace changed hands after the registration was read.
func TestAgentRetiresOnlyTheEnvironmentsOwnRelease(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	apply := e.command(1, 1, "one")
	wantAck(t, e, apply, roundOn(t, newAgent(t, g, nil), g, apply))
	e.tombstone(t, 1, 2)
	other := "0f000000-0000-4000-8000-000000000098"
	r := &retirer{done: true}
	a := newAgent(t, g, func(c *deliveryagent.Config) {
		c.Reader = foreignReader{Reader: agent, environmentUID: other}
		c.Retirer = r
	})
	retire := e.retirement(1, 2)
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "is environment "+other+"'s")
	if asked := r.asked(); len(asked) != 0 {
		t.Fatalf("the cell was asked %+v over another environment's release", asked)
	}
}

// The restore fence holds for a retirement: a retire sent before a restore of the API
// database, at a lower restore generation than the release, never ends the release the
// restored API delivered, though its key is newer.
func TestAgentNeverRetiresAcrossTheRestoreFence(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	apply := e.command(1, 1, "restored")
	apply.RestoreGeneration = 2
	wantAck(t, e, apply, roundOn(t, a, g, apply))
	e.tombstone(t, 1, 2)
	retire := e.retirement(1, 2)
	retire.RestoreGeneration = 1
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "above the retirement's 1")
	if asked := r.asked(); len(asked) != 0 {
		t.Fatalf("the cell was asked %+v across the restore fence", asked)
	}
}

// The registration's tombstone is the cell's record of the deletion: the deletion's retire
// claimed again after it was written, its confirmation lost or the namespace still going, is
// handed to the retirer again and confirmed once it ended.
func TestAgentRetiresATombstonedEnvironmentAgain(t *testing.T) {
	e := newEnv(t, 1)
	e.reg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	if err := registry.Update(context.Background(), e.reg); err != nil {
		t.Fatal(err)
	}
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	retire := e.retirement(1, 2)
	wantRetired(t, roundOn(t, a, g, retire), retire)
	if asked := r.asked(); len(asked) != 1 || asked[0].Key != (deliveryagent.Key{Epoch: 1, Revision: 2}) {
		t.Fatalf("the cell was asked %+v, want the retirement at epoch 1 revision 2", asked)
	}
}

// The restore fence holds with no release in the cell: a retire from before a restore that
// raised the registration's restore generation never reaches the retirer.
func TestAgentNeverRetiresBelowTheRegistrationsRestoreGeneration(t *testing.T) {
	e := newEnv(t, 1)
	e.tombstone(t, 1, 1)
	e.reg.Spec.RestoreGeneration = 2
	if err := registry.Update(context.Background(), e.reg); err != nil {
		t.Fatal(err)
	}
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	retire := e.retirement(1, 1)
	retire.RestoreGeneration = 1
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "above the retirement's 1")
	if asked := r.asked(); len(asked) != 0 {
		t.Fatalf("the cell was asked %+v across the registration's restore fence", asked)
	}
	retire.RestoreGeneration = 2
	wantRetired(t, roundOn(t, a, g, retire), retire)
	if asked := r.asked(); len(asked) != 1 || asked[0].RestoreGeneration != 2 {
		t.Fatalf("the cell was asked %+v, want one retirement at restore generation 2", asked)
	}
}

// A1 of the tombstone contract: a deletion's retire is taken only once core recorded the
// deletion in the cell, a tombstone on the registration that covers the command's epoch. Before
// that it is given back and the cell is not asked, so nothing of the environment ends on a retire
// core has not made final.
func TestAgentGivesBackADeletionsRetireUntilTheTombstoneCoversItsEpoch(t *testing.T) {
	e := newEnv(t, 1)
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	apply := e.command(1, 1, "snapshot one")
	wantAck(t, e, apply, roundOn(t, a, g, apply))

	deletion := e.retirement(2, 3)
	wantDeferral(t, roundOn(t, a, g, deletion), deletion, deliveryagent.RetryTombstone, "no tombstone at epoch 2 yet")
	e.tombstone(t, 1, 2)
	wantDeferral(t, roundOn(t, a, g, deletion), deletion, deliveryagent.RetryTombstone, "no tombstone at epoch 2 yet")
	if asked := r.asked(); len(asked) != 0 {
		t.Fatalf("the cell was asked %+v before the tombstone covered the deletion's epoch", asked)
	}
	e.tombstone(t, 2, 3)
	wantRetired(t, roundOn(t, a, g, deletion), deletion)
}

// A2 of the tombstone contract: a move's retire is not the deletion's, and this agent carries
// none yet. It is given back as an operation the cell does not support, and the cell is not
// asked, whatever the tombstone says.
func TestAgentGivesBackAMovesRetire(t *testing.T) {
	e := newEnv(t, 1)
	e.tombstone(t, 2, 3)
	g := &gateway{}
	r := &retirer{done: true}
	a := newAgent(t, g, withRetirer(r))
	move := e.retirement(2, 3)
	move.OperationKind = "move"
	wantDeferral(t, roundOn(t, a, g, move), move, deliveryagent.RetryUnsupported, "apply commands only")
	if asked := r.asked(); len(asked) != 0 {
		t.Fatalf("the cell was asked %+v for a move's retire", asked)
	}
}
