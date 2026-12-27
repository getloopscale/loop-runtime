// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
)

// An agent that lost the lease and still runs (the "old leader returns" row of the failure
// matrix) never takes the release back to an older revision. Three fences hold it, each
// alone: its write is conditional on the version it read, so the new leader's write in
// between turns it into a deferral; its next round reads the release again and refuses a
// command below what the cell holds; and a write that went past both, on the release it
// just read, is refused by the cell's admission, which wants a changed spec to carry a
// higher revision.
func TestADeposedAgentsLateWriteDoesNotRegressTheRelease(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	gLeader := &gateway{}
	leader := newAgent(t, gLeader, nil)
	three := e.command(1, 3, "three")
	wantAck(t, e, three, roundOn(t, leader, gLeader, three))

	// The deposed agent read revision 3 for its command of revision 4. Between that read
	// and its write, the new leader delivers revision 5.
	four := e.command(1, 4, "four")
	five := e.command(1, 5, "five")
	leaderDelivered := false
	w := &writer{Client: agent, before: func() {
		if leaderDelivered {
			return
		}
		leaderDelivered = true
		wantAck(t, e, five, roundOn(t, leader, gLeader, five))
	}}
	gDeposed := &gateway{}
	deposed := newAgent(t, gDeposed, func(c *deliveryagent.Config) { c.Writer = w })
	wantDeferral(t, roundOn(t, deposed, gDeposed, four), four, deliveryagent.RetryWrite, "changed while it was written")
	if !leaderDelivered {
		t.Fatal("the deposed agent wrote nothing, so the test raced nothing")
	}
	held := e.release(t)
	if held.Spec.Revision != 5 || string(held.Spec.Snapshot) != "five" {
		t.Fatalf("release after the late write = revision %d %q, want the new leader's 5", held.Spec.Revision, held.Spec.Snapshot)
	}

	// Its next round on the same command reads the release again and fails the command.
	wantReply(t, roundOn(t, deposed, gDeposed, four), "fail", four,
		"the cell holds epoch 1 revision 5, above the command's epoch 1 revision 4")
	if r := e.release(t); r.ResourceVersion != held.ResourceVersion {
		t.Fatalf("the release changed for a command below it: revision %d", r.Spec.Revision)
	}

	// A write under the agent's identity that skips both checks, over the version it just
	// read, is refused by the cell's admission.
	stale := e.release(t)
	stale.Spec.Revision, stale.Spec.Snapshot = 4, []byte("four")
	err := agent.Update(ctx, stale)
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "must carry a higher revision") {
		t.Fatalf("a lower revision over the current release: %v, want the admission's refusal", err)
	}
	if r := e.release(t); r.ResourceVersion != held.ResourceVersion || r.Spec.Revision != 5 {
		t.Fatalf("release after the refused write = revision %d, want 5 unchanged", r.Spec.Revision)
	}
}
