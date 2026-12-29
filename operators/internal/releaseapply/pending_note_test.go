// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply

import (
	"fmt"
	"strings"
	"testing"
)

// The Event of a wait is refused past its note's limit: many attempts holding a release must
// still be reported, by the ones that fit and how many more there are.
func TestTheNoteOfAWaitFitsAnEvent(t *testing.T) {
	var waits []string
	for i := range 40 {
		waits = append(waits, fmt.Sprintf("%032x (create apps/deployments tenant-a-production/web-%02d: no answer, no read, no audit log)", i, i))
	}
	note := pendingNote("tenant-a-production", waits)
	if len(note) > eventNoteLimit {
		t.Fatalf("the note holds %d bytes, past the %d an Event takes: %q", len(note), eventNoteLimit, note)
	}
	if !strings.HasPrefix(note, "40 barrier attempt(s)") || !strings.Contains(note, waits[0]) || !strings.Contains(note, " more") {
		t.Fatalf("the note does not say how many attempts wait, the first, and how many more: %q", note)
	}
	if few := pendingNote("e", waits[:2]); !strings.Contains(few, waits[0]) || !strings.HasSuffix(few, waits[1]) {
		t.Fatalf("a note with room for every attempt does not name them all: %q", few)
	}
}
