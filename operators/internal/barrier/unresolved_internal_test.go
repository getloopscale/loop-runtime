// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package barrier

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Unresolved returns the answers a write received and could not resolve, and nothing for the
// status of another request the error also carries: an apply whose answer was lost and whose
// hand back read was refused 403 holds no evidence that the apply was refused.
func TestUnresolvedReturnsOnlyTheWritesOwnAnswers(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "cm", errors.New("no"))
	lostApply := errors.Join(fmt.Errorf("apply of cm: %w", errors.New("connection reset")), nil,
		fmt.Errorf("hand back the entries of cm: %w", forbidden))
	if got := Unresolved(lostApply); len(got) != 0 {
		t.Fatalf("a lost apply with a refused hand back read: %+v, want no evidence", got)
	}
	if _, ok := FromAnswer("apply", lostApply); !ok {
		t.Fatal("FromAnswer no longer takes another request's status for the apply's: this test's premise is gone")
	}

	refused := Evidence{Attempt: "create", Kind: EvidenceAnswer, Code: 409}
	handBack := Evidence{Attempt: "hand-back", Kind: EvidenceAnswer, Code: 200}
	both := errors.Join(
		fmt.Errorf("%w: created after the read: %w", ErrApplyConflict, errors.Join(apierrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, "cm"), &resolveError{attempt: "create", err: errors.New("record down"), evidence: refused})),
		fmt.Errorf("hand back the entries of cm: %w", &resolveError{attempt: "hand-back", err: errors.New("record down"), evidence: handBack}))
	if got := Unresolved(both); !slices.Equal(got, []Evidence{refused, handBack}) {
		t.Fatalf("Unresolved %+v, want the CREATE's and the hand back's answers", got)
	}
}
