// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// deliveryStateOf is every row the outbox holds of the environment, as JSON, without the
// columns a status accepted always moves: the sequence accepted and when it arrived.
func (f deliveryOutboxFixture) deliveryStateOf(t *testing.T, env ports.DeliveryEnvironment) string {
	t.Helper()
	var state string
	if err := f.admin.QueryRow(context.Background(), `SELECT jsonb_build_object(
		'environments', (SELECT jsonb_agg(to_jsonb(e)) FROM delivery_environments e WHERE e.environment_uid = $1),
		'revisions', (SELECT jsonb_agg(to_jsonb(r) ORDER BY r.revision) FROM delivery_revisions r WHERE r.environment_uid = $1),
		'commands', (SELECT jsonb_agg(to_jsonb(c) ORDER BY c.id) FROM delivery_commands c WHERE c.environment_uid = $1),
		'cell_states', (SELECT jsonb_agg(to_jsonb(s) - 'accepted_seq' - 'status_received_at' - 'updated_at' ORDER BY s.cell_id)
			FROM delivery_cell_states s WHERE s.environment_uid = $1),
		'retired_uids', (SELECT jsonb_agg(to_jsonb(u) ORDER BY u.resource_uid) FROM delivery_retired_uids u WHERE u.environment_uid = $1),
		'retired_records', (SELECT jsonb_agg(to_jsonb(r) ORDER BY r.record_uid) FROM delivery_retired_records r WHERE r.environment_uid = $1)
	)::text`, env.UID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// StatusBinding's H3 seen from the API: the agent reports its newest status again, under a
// new sequence, whether the last one was lost on the way or its answer was lost after the
// API accepted it. Either way the status sent again is accepted, through the gateway as the
// agent's client speaks to it, and changes nothing the outbox holds but the sequence
// accepted and when it arrived: no command, binding, retirement or observation.
func TestDeliveryStatusSentAgainIsAcceptedWithNoChange(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "status-again", "cell-0")
	f.record(t, doutTenant, deliveryRequest(doutTenant, env, uuid.NewString(), "status-again"))
	gw := startCellGatewayOn(t, f)
	client := gw.cellAPIClient(t, "cell-0")
	ctx := context.Background()

	claimed, err := client.Claim(ctx, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %+v, %v; want the revision's apply", claimed, err)
	}
	cmd := claimed[0]
	if err := client.Acknowledge(ctx, cmd.ID, cellapi.Acknowledgement{
		ClaimID: cmd.ClaimID, ResourceUID: "uid-a", RecordUID: testRecord, Generation: 1, SnapshotDigest: cmd.SnapshotDigest,
	}); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	observed := func(seq int64) cellapi.Status {
		return cellapi.Status{
			EnvironmentUID: cmd.EnvironmentUID, ResourceUID: "uid-a", RecordUID: testRecord, Seq: seq,
			PlacementEpoch: cmd.PlacementEpoch, Revision: cmd.Revision, Generation: 1, ObservedGeneration: 1,
			Ready: true, SnapshotDigest: cmd.SnapshotDigest,
		}
	}
	if err := client.ReportStatus(ctx, observed(2)); err != nil {
		t.Fatalf("status 2: %v", err)
	}
	before := f.deliveryStateOf(t, env)

	// Status 3 is lost before it reaches the gateway; the agent reports again under 4.
	if err := client.ReportStatus(ctx, observed(4)); err != nil {
		t.Fatalf("status 4, after 3 was lost: %v", err)
	}
	if got := f.cellState(t, env).AcceptedSeq; got != 4 {
		t.Fatalf("accepted sequence %d, want 4", got)
	}
	if after := f.deliveryStateOf(t, env); after != before {
		t.Fatalf("status 4 changed the outbox:\nbefore %s\nafter  %s", before, after)
	}

	// Status 5 is accepted and its answer lost; the agent reports again under 6.
	if err := client.ReportStatus(ctx, observed(5)); err != nil {
		t.Fatalf("status 5: %v", err)
	}
	if err := client.ReportStatus(ctx, observed(6)); err != nil {
		t.Fatalf("status 6, after the answer to 5 was lost: %v", err)
	}
	if got := f.cellState(t, env).AcceptedSeq; got != 6 {
		t.Fatalf("accepted sequence %d, want 6", got)
	}
	if after := f.deliveryStateOf(t, env); after != before {
		t.Fatalf("statuses 5 and 6 changed the outbox:\nbefore %s\nafter  %s", before, after)
	}
}
