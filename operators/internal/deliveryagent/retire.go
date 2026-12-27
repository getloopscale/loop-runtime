// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent

import (
	"context"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// Key is the order of an environment's commands in a cell: (epoch, revision), lexicographic.
type Key struct {
	Epoch    int64
	Revision int64
}

func (k Key) internal() key { return key{k.Epoch, k.Revision} }

// Retirement is what the cell is asked to end: an environment, the namespaces its
// registration authorizes, and the key of the retire command.
type Retirement struct {
	Identity   loopruntimev1.EnvironmentIdentity
	Namespaces []loopruntimev1.AuthorizedNamespace
	Key        Key
	// RestoreGeneration is the retire command's: the retirer fences the tombstone it writes
	// with it.
	RestoreGeneration int64
}

// Retirer ends an environment in the cell: the deletion on the write barrier (package
// envdeletion), which closes the environment's record, drains its writes, deletes its
// namespaces and ends on a proof of absence. The agent confirms a retirement only once Retire
// says it is done.
type Retirer interface {
	// Retiring returns the key of the retirement the cell has under way, or has ended, for the
	// environment, and false when there is none.
	Retiring(ctx context.Context, environmentUID string) (Key, bool, error)
	// Retire takes the retirement as far as it can. It returns true once nothing of the
	// environment is left in the cell; otherwise the reason it waits.
	Retire(ctx context.Context, r Retirement) (done bool, reason string, err error)
}

// retire is DeliveryProtocol's WriteCmd for a retire command, then ReportDeleted. A retire is
// never failed, since the outbox ends a deletion's retirement only by its confirmation
// (LD043): every refusal gives it back.
func (a *Agent) retire(ctx context.Context, cmd cellapi.Command) outcome {
	t, why := a.target(ctx, cmd)
	if why != nil {
		if why.fail {
			// The registration's epoch refuses the command: the cell authorizes a newer one, so
			// the outbox holds a newer command and this one is not current.
			return giveBack(RetryNotRegistered, "%s", why.reason)
		}
		return *why
	}
	// A1 of the tombstone contract: the cell ends nothing of the environment before core
	// recorded the deletion in it, a tombstone that covers the command's epoch.
	if t.tombstone == nil || t.tombstone.DeletedUpToEpoch < cmd.PlacementEpoch {
		return giveBack(RetryTombstone, "the registration has no tombstone at epoch %d yet", cmd.PlacementEpoch)
	}
	want := key{cmd.PlacementEpoch, cmd.Revision}
	current, err := a.read(ctx, t.namespace)
	if err != nil {
		return giveBack(RetryWrite, "read the release before retiring: %v", err)
	}
	// A retirement is taken only at a key newer than the release the cell holds, so a retire
	// sent before a newer revision never ends it. Defence in depth: the deletion's retire comes
	// with a tombstone, and the agent writes nothing for it.
	if current != nil && !want.newerThan(keyOf(current)) {
		return giveBack(RetryWrite, "the cell holds %s, not older than the retirement's %s", keyOf(current), want)
	}
	if current != nil && current.Spec.Identity != t.identity {
		return foreignRelease(current, t)
	}
	// The restore fence: a retire from before a restore of the API database never ends what
	// the restored API registered or delivered since.
	fence := t.restoreGeneration
	if current != nil {
		fence = max(fence, generationOf(current))
	}
	if cmd.RestoreGeneration < fence {
		return giveBack(RetryWrite, "the cell holds restore generation %d, above the retirement's %d", fence, cmd.RestoreGeneration)
	}
	// RetireCoversHeld: a retirement under way at a newer key, the deletion's, is never taken
	// back to an older one sent before it.
	under, ok, err := a.cfg.Retirer.Retiring(ctx, cmd.EnvironmentUID)
	if err != nil {
		return giveBack(RetryWrite, "read the retirement under way: %v", err)
	}
	if ok && under.internal().newerThan(want) {
		return giveBack(RetryWrite, "the retirement's %s is older than the retirement under way at %s", want, under.internal())
	}
	done, reason, err := a.cfg.Retirer.Retire(ctx, Retirement{
		Identity: t.identity, Namespaces: t.namespaces, Key: Key{Epoch: want.epoch, Revision: want.revision},
		RestoreGeneration: cmd.RestoreGeneration,
	})
	switch {
	case err != nil:
		return giveBack(RetryWrite, "retire the environment: %v", err)
	case !done:
		return giveBack(RetryWrite, "the retirement waits: %s", reason)
	}
	return outcome{retired: true}
}
