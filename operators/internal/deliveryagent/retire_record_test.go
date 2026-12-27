// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"context"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/operators/internal/barrier"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/deliveryagent"
)

// recordAs writes the environment's barrier record as the cell operator's retirement leaves it,
// at phase with the retirement's key, in the barrier's encoding (barrier.Store), as an admin:
// the agent under test only reads it.
func (e *env) recordAs(t *testing.T, phase barrier.Phase, epoch, revision int64) {
	t.Helper()
	ctx := context.Background()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: celltest.PlatformNamespace, Name: barrier.Name(e.id.EnvironmentUID)}}
	err := cell.Admin.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	cm.Data = map[string]string{"generation": "1", "phase": string(phase), "namespaces": `["` + e.namespace + `"]`, "resources": "[]",
		deliveryagent.RetireEpochKey: strconv.FormatInt(epoch, 10), deliveryagent.RetireRevisionKey: strconv.FormatInt(revision, 10),
		deliveryagent.RetireRestoreGenerationKey: "1"}
	if apierrors.IsNotFound(err) {
		if err := cell.Admin.Create(ctx, cm); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := cell.Admin.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
}

// The agent's retirer reads what the cell operator's retirement left, as the agent, and writes
// nothing (A12 of the tombstone contract). It confirms a deletion's retire only once the record
// is Deleted at a key not older than the command's and no namespace of the environment is left;
// until then it gives the command back with what it waits for.
func TestAgentConfirmsADeletionOnlyOnTheRecordTheOperatorEnded(t *testing.T) {
	e := newEnv(t, 1)
	e.tombstone(t, 1, 2)
	g := &gateway{}
	r := &deliveryagent.RecordRetirer{Reader: agent, Namespace: celltest.PlatformNamespace}
	a := newAgent(t, g, withRetirer(r))
	retire := e.retirement(1, 2)

	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "has not started the retirement")
	e.recordAs(t, barrier.PhaseClosing, 1, 2)
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "is Closing")
	e.recordAs(t, barrier.PhaseDeleted, 1, 1)
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "older than the retirement's epoch 1 revision 2")
	e.recordAs(t, barrier.PhaseDeleted, 1, 2)
	wantDeferral(t, roundOn(t, a, g, retire), retire, deliveryagent.RetryWrite, "left in the cell: "+e.namespace)
	e.removeNamespace(t)
	wantRetired(t, roundOn(t, a, g, retire), retire)

	// A retire sent before the deletion's, at an older key, is not taken back below it.
	older := e.retirement(1, 1)
	wantDeferral(t, roundOn(t, a, g, older), older, deliveryagent.RetryWrite, "older than the retirement under way")
}
