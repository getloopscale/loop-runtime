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
			{File: "snapshot.go", From: `if _, ok, _ := unstructured.NestedFieldNoCopy(o.Manifest, "metadata", "ownerReferences"); ok {`, To: `if len(u.GetOwnerReferences()) > 0 {`}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "object_with_owner_references_that_do_not_convert"},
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
		{Name: "a manifest with the environment's labels is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "for _, key := range []string{TenantUIDLabel, ProjectUIDLabel, EnvironmentUIDLabel} {", To: "for _, key := range []string{} {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "object_with_the_environment_label"},
		{Name: "a number in another form is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if n, ok := nonCanonicalNumber(o.Manifest); ok {", To: "if n, ok := nonCanonicalNumber(o.Manifest); ok && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "negative_zero"},
		{Name: "null objects are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if s.Objects == nil {", To: "if s.Objects == nil && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "objects_null"},
		{Name: "a snapshot without roots is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if len(s.Roots) == 0 {", To: "if len(s.Roots) == 0 && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "no_roots"},
		{Name: "a root name that is not a label is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if !rootNamePattern.MatchString(r.Name) || len(r.Name) > 63 {", To: "if len(r.Name) > 63 {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "root_name_not_a_label"},
		{Name: "roots out of order or repeated are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if i > 0 && s.Roots[i-1].Name >= r.Name {", To: "if i > 0 && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "root_repeated"},
		{Name: "references out of order are read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if r.RefersTo == nil || !slices.IsSorted(r.RefersTo) ||", To: "if r.RefersTo == nil ||"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "refersTo_out_of_order"},
		{Name: "a root is added beside the owners an object named", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "obj.SetOwnerReferences([]metav1.OwnerReference{{", To: "obj.SetOwnerReferences(append(obj.GetOwnerReferences(), metav1.OwnerReference{"},
			{File: "snapshot.go", From: "Controller: &yes, BlockOwnerDeletion: &yes,\n\t}})", To: "Controller: &yes, BlockOwnerDeletion: &yes,\n\t}))"}},
			CaughtBy: []string{"TestObjectHangsFromItsRoot"}, Cause: "want the root alone"},
		{Name: "an object held twice is read", Edits: []mutationtest.Edit{
			{File: "snapshot.go", From: "if first, ok := held[id]; ok {", To: "if first, ok := held[id]; ok && false {"}},
			CaughtBy: []string{"TestSnapshotThatBreaksTheFormatIsRefused"}, Cause: "for an object held twice"},
	})
}
