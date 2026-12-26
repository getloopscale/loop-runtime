// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// The cell learns how the API ended the operation of its candidate (ApplyDesign.tla
// Requery) through the delivery agent: the agent asks the gateway for the outcome of the
// revision a release's spec names, and records a terminal one in the release's
// status.candidateOutcome, which the operator confirms or gives up its candidate on.
//
// Only a revision the operator admitted (status.intent names it) may be the operator's
// candidate: the operator writes the intent before it prepares anything of a revision, and
// it admits a revision only once no other one is its candidate (releaseapply Settle). So
// the agent records the outcome of a revision only once the operator admitted it, and
// before it replaces an admitted revision with a newer one. The release holds one outcome,
// and the one it replaces is of an earlier revision, which the operator no longer holds.
// A release whose revision the operator never admitted is replaced as before: nothing of
// that revision was prepared.

// terminalOutcome is the release's form of a terminal outcome of the gateway, and false
// for one that is not terminal.
func terminalOutcome(outcome string) (loopruntimev1.CandidateOutcomeValue, bool) {
	switch outcome {
	case cellapi.CandidateSucceeded:
		return loopruntimev1.CandidateSucceeded, true
	case cellapi.CandidateFailed:
		return loopruntimev1.CandidateFailed, true
	case cellapi.CandidateCancelled:
		return loopruntimev1.CandidateCancelled, true
	case cellapi.CandidateSuperseded:
		return loopruntimev1.CandidateSuperseded, true
	}
	return "", false
}

// candidateOf is what the agent asks the gateway about for a release: the epoch and
// revision of its spec, or none for a release that is not there.
func candidateOf(rel *loopruntimev1.EnvironmentRelease) cellapi.CandidateRef {
	if rel == nil {
		return cellapi.CandidateRef{}
	}
	return cellapi.CandidateRef{PlacementEpoch: rel.Spec.Epoch, Revision: rel.Spec.Revision}
}

// recorded reports whether the release holds the outcome of the spec's revision.
func recorded(rel *loopruntimev1.EnvironmentRelease) bool {
	out := rel.Status.CandidateOutcome
	return out != nil && out.Epoch == rel.Spec.Epoch && out.Revision == rel.Spec.Revision
}

// admitted reports whether the operator admitted the spec's revision, so it may hold it as
// its candidate.
func admitted(rel *loopruntimev1.EnvironmentRelease) bool {
	in := rel.Status.Intent
	return in != nil && in.Epoch == rel.Spec.Epoch && in.Revision == rel.Spec.Revision
}

// recordOutcome writes the terminal outcome of the release's spec to its status, under the
// agent's field manager, on condition that the release is still at the resourceVersion
// read: a release that moved since is read again by the next pass.
func recordOutcome(ctx context.Context, w client.SubResourceWriter, rel *loopruntimev1.EnvironmentRelease, outcome loopruntimev1.CandidateOutcomeValue) error {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": loopruntimev1.GroupVersion.String(),
		"kind":       "EnvironmentRelease",
		"metadata":   map[string]any{"name": rel.Name, "namespace": rel.Namespace, "resourceVersion": rel.ResourceVersion},
		"status": map[string]any{"candidateOutcome": map[string]any{
			"epoch": rel.Spec.Epoch, "revision": rel.Spec.Revision, "outcome": string(outcome),
		}},
	}}
	if err := w.Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(FieldOwner)); err != nil {
		return fmt.Errorf("record outcome %s of epoch %d revision %d on release %s/%s: %w",
			outcome, rel.Spec.Epoch, rel.Spec.Revision, rel.Namespace, rel.Name, err)
	}
	return nil
}
