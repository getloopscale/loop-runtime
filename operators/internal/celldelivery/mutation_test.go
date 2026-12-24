// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// Each guard of the snapshot format and of an object's root, removed, must fail the test
// that names it, for the cause it names.
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "a snapshot of another schema version is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if *head.SchemaVersion != SnapshotSchemaVersion {", To: "if *head.SchemaVersion != SnapshotSchemaVersion && false {"}},
			CaughtBy: []string{"TestSnapshotOfAnotherSchemaVersionIsRefused"}, Cause: "want ErrSnapshotVersion"},
		{Name: "a snapshot with no version is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if head.SchemaVersion == nil {\n\t\treturn Snapshot{}, fmt.Errorf(\"%w: no schemaVersion\", ErrSnapshotVersion)\n\t}", To: "if head.SchemaVersion == nil {\n\t\thead.SchemaVersion = new(int)\n\t\t*head.SchemaVersion = SnapshotSchemaVersion\n\t}"}},
			CaughtBy: []string{"TestSnapshotOfAnotherSchemaVersionIsRefused"}, Cause: "no version"},
		{Name: "a snapshot in other bytes is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if !bytes.Equal(canonical, raw) {", To: "if !bytes.Equal(canonical, raw) && false {"}},
			CaughtBy: []string{"TestSnapshotNotCanonicallyEncodedIsRefused"}, Cause: "want ErrSnapshotNotCanonical"},
		{Name: "a cycle of references is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: `if cycle := referenceCycle(known); cycle != "" {`, To: `if cycle := referenceCycle(known); cycle != "" && false {`}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "want ErrSnapshotInvalid for a cycle"},
		{Name: "a manifest with owner references is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(u.GetOwnerReferences()) > 0 {", To: "if len(u.GetOwnerReferences()) > 0 && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "object_with_an_owner_reference"},
		{Name: "an object of an unknown root is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if _, ok := known[o.Root]; !ok {", To: "if _, ok := known[o.Root]; !ok && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "object_of_an_unknown_root"},
		{Name: "a snapshot has no size bound", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(raw) > MaxSnapshotBytes {", To: "if len(raw) > MaxSnapshotBytes && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "for the size"},
		{Name: "a root's deletion does not wait for its objects", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "Controller: &yes, BlockOwnerDeletion: &yes,", To: "Controller: &yes,"}},
			CaughtBy: []string{"TestObjectHangsFromItsRoot"}, Cause: "blocking its deletion"},
		{Name: "a root not created yet owns an object", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: `if root.UID == "" || root.Name == "" {`, To: `if root.Name == "" {`}},
			CaughtBy: []string{"TestObjectHangsFromItsRoot"}, Cause: "want ErrNoRoot"},
	})
}
