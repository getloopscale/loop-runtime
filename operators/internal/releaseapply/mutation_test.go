// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package releaseapply_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls: each mutant breaks one guard of the production code and names the
// tests that must fail with it, and what they must say (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a new intent starts effects before it is recorded", Edits: []mutationtest.Edit{
		{File: "state.go", From: "return Decision{Status: st, Persist: true}", To: "return Decision{Status: st, Persist: true, Effects: true}"}},
		CaughtBy: []string{"TestNoEffectBeforeTheIntentIsRecorded"},
		Cause:    "want the intent recorded and no effect"},
	{Name: "the reconciler starts effects without its finalizer", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "if release.DeletionTimestamp == nil && !slices.Contains(", To: "if false && !slices.Contains("}},
		CaughtBy: []string{"TestEffectsStartOnlyAfterFinalizerAndIntentArePersisted"},
		Cause:    "want the finalizer alone"},
	{Name: "the reconciler starts effects on the read that decided the intent", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\t\treturn reconcile.Result{}, nil\n\t}\n\tif !d.Effects {", To: "\t\td.Effects = true\n\t}\n\tif !d.Effects {"}},
		CaughtBy: []string{"TestEffectsStartOnlyAfterFinalizerAndIntentArePersisted", "TestNewRevisionIsIntendedBeforeItsEffects"},
		Cause:    "no effect"},
	{Name: "the intent is written without the resourceVersion of the read", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "\"uid\": string(release.UID), \"resourceVersion\": release.ResourceVersion,", To: "\"uid\": string(release.UID),"}},
		CaughtBy: []string{"TestIntentOfAStaleReadIsRefused"},
		Cause:    "want a conflict"},
	{Name: "the status is written by a whole-object update", Edits: []mutationtest.Edit{
		{File: "reconciler.go", From: "if err := r.Client.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(apply),\n\t\t\tclient.FieldOwner(FieldManagerStatus)); err != nil {",
			To: "release.Status = d.Status\n\t\t_ = apply\n\t\tif err := r.Client.Status().Update(ctx, release, client.FieldOwner(FieldManagerStatus)); err != nil {"}},
		CaughtBy: []string{"TestStatusWriteKeepsWhatOtherWritersOwn"},
		Cause:    "want apply only"},
	{Name: "a lower revision replaces the intent", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case c < 0:", To: "case c < 0 && false:"}},
		CaughtBy: []string{"TestOlderOrChangedSpecIsRefused"},
		Cause:    "want it kept"},
	{Name: "another snapshot under the intent's revision replaces it", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case c == 0 && want.SnapshotDigest != st.Intent.SnapshotDigest:", To: "case c == 0 && want.SnapshotDigest != st.Intent.SnapshotDigest && false:"}},
		CaughtBy: []string{"TestOlderOrChangedSpecIsRefused"},
		Cause:    "the same revision with another snapshot"},
	{Name: "the intent is compared by revision alone", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case a.Epoch != b.Epoch:", To: "case false:"}},
		CaughtBy: []string{"TestOlderOrChangedSpecIsRefused", "TestNewRevisionInvalidatesReadiness"},
		Cause:    "epoch"},
	{Name: "a new intent keeps the observations of the previous revision", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tst.Components = nil\n", To: "\n"}},
		CaughtBy: []string{"TestNewRevisionInvalidatesReadiness", "TestNewRevisionIsIntendedBeforeItsEffects"},
		Cause:    "observation"},
	{Name: "a new intent keeps Ready", Edits: []mutationtest.Edit{
		{File: "state.go", From: "\tsetCondition(&st, r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, ReasonRevisionAccepted,", To: "\t_ = fmt.Sprint(r.Generation, loopruntimev1.TypeReady, metav1.ConditionFalse, ReasonRevisionAccepted,"}},
		CaughtBy: []string{"TestNoEffectBeforeTheIntentIsRecorded", "TestNewRevisionInvalidatesReadiness", "TestNewRevisionIsIntendedBeforeItsEffects"},
		Cause:    "Ready"},
	{Name: "a deleted release starts effects", Edits: []mutationtest.Edit{
		{File: "state.go", From: "return Decision{Status: st, Persist: changed}\n\t}\n\twant := IntentOf(r)", To: "return Decision{Status: st, Persist: changed, Effects: true}\n\t}\n\twant := IntentOf(r)"}},
		CaughtBy: []string{"TestDeletionStartsNoEffect"},
		Cause:    "want Deleting recorded and no effect"},
	{Name: "a component of another revision certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case obs[0].Revision != st.Intent.Revision:", To: "case false:"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "a component ready for the previous revision"},
	{Name: "a status of an older generation certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if st.ObservedGeneration != r.Generation || st.Intent == nil", To: "if st.Intent == nil"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "a status of an older generation"},
	{Name: "a component that is not Ready certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case obs[0].State != loopruntimev1.ComponentReady:", To: "case obs[0].State == \"\":"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "a server ready and its worker progressing"},
	{Name: "a declared component without an observation certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "case len(obs) != 1:", To: "case len(obs) > 1:"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "a declared component not observed"},
	{Name: "an observation the revision does not declare is ignored", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if !seen[name] {", To: "if false {"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "an observed component the revision does not declare"},
	{Name: "a revision without components certifies", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if len(declared) == 0 {", To: "if false {"}},
		CaughtBy: []string{"TestReadyNeedsEveryDeclaredComponentOfTheRevision"},
		Cause:    "no component declared"},
	{Name: "a message passes its bound", Edits: []mutationtest.Edit{
		{File: "state.go", From: "if utf8.RuneCountInString(s) <= n {", To: "if true {"}},
		CaughtBy: []string{"TestStatusMessagesStayWithinTheirBound"},
		Cause:    "want 1024"},
}

func TestMutationsAreCaught(t *testing.T) {
	// The reconciler tests share one API server per run; one mutant at a time keeps the
	// runs from competing for the runner's CPUs.
	mutationtest.RunWith(t, mutationtest.Config{Parallel: 1}, mutants)
}
