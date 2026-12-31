// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls of the outcome the agent records (outcome.go): each mutant breaks
// one guard and names the tests that must fail with it (see package mutationtest).
var mutants = []mutationtest.Mutant{
	{Name: "a newer command replaces an admitted revision without its outcome", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "admitted(current) && !recorded(current) {", To: "admitted(current) && !recorded(current) && false {"}},
		CaughtBy: []string{"TestAgentRecordsTheOutcomeOfTheRevisionItReplaces"},
		Cause:    "want one defer"},
	{Name: "the agent asks about a revision the operator never admitted", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "admitted(current) && !recorded(current) {", To: "!recorded(current) {"}},
		CaughtBy: []string{"TestAgentReplacesARevisionTheOperatorNeverAdmitted"},
		Cause:    "want one acknowledgement"},
	{Name: "the agent records an outcome that is not terminal", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "\tif !terminal {\n\t\to := giveBack(", To: "\tif !terminal && false {\n\t\to := giveBack("}},
		CaughtBy: []string{"TestAgentRecordsTheOutcomeOfTheRevisionItReplaces"},
		Cause:    "want it to mention"},
	{Name: "the agent replaces a release another write moved", Edits: []mutationtest.Edit{
		{File: "agent.go", From: "case keyOf(again) != replaced || !recorded(again):", To: "case false:"}},
		CaughtBy: []string{"TestAgentReplacesOnlyTheReleaseWhoseOutcomeItRecorded"},
		Cause:    "want one defer"},
	{Name: "an outcome is taken as recorded whatever its revision", Edits: []mutationtest.Edit{
		{File: "outcome.go", From: "return out != nil && out.Epoch == rel.Spec.Epoch && out.Revision == rel.Spec.Revision", To: "return out != nil"}},
		CaughtBy: []string{"TestAgentRecordsTheOutcomeOfTheRevisionItReplaces"},
		Cause:    "want revision 3 and"},
	{Name: "the reporter records no outcome", Edits: []mutationtest.Edit{
		{File: "reporter.go", From: "\t\t\tr.record(ctx, held[i], outcomes[i])\n", To: "\t\t\t_, _ = held[i], outcomes[i]\n"}},
		CaughtBy: []string{"TestReporterRecordsTheTerminalOutcomeOfTheRelease", "TestReporterRecordsOnlyARevisionTheOperatorAdmitted"},
		Cause:    "want"},
	{Name: "the reporter asks about no candidate", Edits: []mutationtest.Edit{
		{File: "reporter.go", From: "held[i], candidates[i] = rel, candidateOf(rel)", To: "held[i] = rel"}},
		CaughtBy: []string{"TestReporterRecordsTheTerminalOutcomeOfTheRelease"},
		Cause:    "asked about"},
	{Name: "the reporter records an outcome in flight", Edits: []mutationtest.Edit{
		{File: "reporter.go", From: "\tvalue, terminal := terminalOutcome(got.Outcome)\n\tif rel == nil", To: "\tvalue, terminal := terminalOutcome(got.Outcome)\n\tif !terminal {\n\t\tvalue, terminal = loopruntimev1.CandidateFailed, true\n\t}\n\tif rel == nil"}},
		CaughtBy: []string{"TestReporterRecordsTheTerminalOutcomeOfTheRelease"},
		Cause:    "recorded for an operation in flight"},
	{Name: "the reporter records a revision the operator never admitted", Edits: []mutationtest.Edit{
		{File: "reporter.go", From: " || recorded(rel) || !admitted(rel) {", To: " || recorded(rel) {"}},
		CaughtBy: []string{"TestReporterRecordsOnlyARevisionTheOperatorAdmitted"},
		Cause:    "never admitted"},
	{Name: "an intent of another revision counts as admitted", Edits: []mutationtest.Edit{
		{File: "outcome.go", From: "return in != nil && in.Epoch == rel.Spec.Epoch && in.Revision == rel.Spec.Revision", To: "_ = in\n\treturn true"}},
		CaughtBy: []string{"TestReporterRecordsOnlyARevisionTheOperatorAdmitted", "TestAgentReplacesARevisionTheOperatorNeverAdmitted"},
		Cause:    "never admitted"},
	// The agent's guards of a snapshot's encoding and level, each broken in turn.
	{Name: "the agent hashes the snapshot as it travels", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "cellapi.SnapshotDigest(cmd.SnapshotEncoding, cmd.Snapshot)", To: "cellapi.SnapshotDigest(cellapi.SnapshotEncodingIdentity, cmd.Snapshot)"}},
		CaughtBy: []string{"TestAgentWritesAGzipSnapshotAsItCameAndAcknowledgesItsCanonicalDigest"}, Cause: "does not match its digest"},
	{Name: "the agent acknowledges the digest of the release as it is held", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "return cellapi.StoredSnapshotDigest(r.Spec.Snapshot)", To: "return cellapi.SnapshotDigest(cellapi.SnapshotEncodingIdentity, r.Spec.Snapshot)"}},
		CaughtBy: []string{"TestAgentWritesAGzipSnapshotAsItCameAndAcknowledgesItsCanonicalDigest"}, Cause: "acknowledgement {"},
	{Name: "the agent writes bytes that read in another encoding", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "case cellapi.StoredSnapshotEncoding(cmd.Snapshot) != cmd.SnapshotEncoding:", To: "case false:"}},
		CaughtBy: []string{"TestAgentWritesAGzipSnapshotAsItCameAndAcknowledgesItsCanonicalDigest"}, Cause: "read as encoding"},
	{Name: "the reporter reports the digest of the release as it is held", Edits: []mutationtest.Edit{{File: "reporter.go",
		From: "held, err := releaseDigest(rel)", To: "held, err := cellapi.SnapshotDigest(cellapi.SnapshotEncodingIdentity, rel.Spec.Snapshot)"}},
		CaughtBy: []string{"TestReporterReportsTheCanonicalDigestOfAGzipRelease"}, Cause: "want the canonical bytes'"},
	{Name: "the agent acts on a snapshot above its operator level", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "if why := aboveOperatorLevel(cmd); why != nil {", To: "if why := aboveOperatorLevel(cmd); why != nil && false {"}},
		CaughtBy: []string{"TestAgentFailsASnapshotAboveItsOperatorLevel"}, Cause: "want one fail"},
	{Name: "the agent reads the level of a snapshot as it travels", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "canonical, err := cellapi.DecodeSnapshot(cmd.SnapshotEncoding, cmd.Snapshot)", To: "canonical, err := cmd.Snapshot, error(nil)"}},
		CaughtBy: []string{"TestAgentFailsASnapshotAboveItsOperatorLevel"}, Cause: "want one fail"},
	// The guards of a retirement, each broken alone.
	{Name: "a retire is taken at a key not newer than the release", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "if current != nil && !want.newerThan(keyOf(current)) {", To: "if false && current != nil && !want.newerThan(keyOf(current)) {"}},
		CaughtBy: []string{"TestAgentNeverRetiresAReleaseAtOrAboveTheRetirementsKey"},
		Cause:    "want one defer of"},
	{Name: "a retire takes the retirement under way back to an older key", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "if ok && under.internal().newerThan(want) {", To: "if false && ok && under.internal().newerThan(want) {"}},
		CaughtBy: []string{"TestAgentNeverRetiresBelowTheRetirementUnderWay"},
		Cause:    "want it to mention"},
	{Name: "a retire of an epoch the cell does not authorize is failed", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "\t\tif why.fail {", To: "\t\tif false && why.fail {"}},
		CaughtBy: []string{"TestAgentNeverRetiresBelowTheEpochTheCellAuthorizes"},
		Cause:    "want one defer of"},
	{Name: "a retirement is confirmed before the cell ended it", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "\tcase !done:\n", To: "\tcase false && !done:\n"}},
		CaughtBy: []string{"TestAgentConfirmsARetirementOnlyOnceTheCellRetiredTheEnvironment"}},
	{Name: "a retire is compared with another environment's release", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "if current != nil && current.Spec.Identity != t.identity {", To: "if false && current != nil && current.Spec.Identity != t.identity {"}},
		CaughtBy: []string{"TestAgentRetiresOnlyTheEnvironmentsOwnRelease"}},
	{Name: "a retire crosses the restore fence", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "fence = max(fence, generationOf(current))", To: "fence = max(fence, 0)"}},
		CaughtBy: []string{"TestAgentNeverRetiresAcrossTheRestoreFence"},
		Cause:    "want one defer of"},
	{Name: "a tombstone refuses the deletion's retire claimed again", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "DeletedUpToEpoch >= cmd.PlacementEpoch && cmd.Kind != cellapi.CommandRetire:", To: "DeletedUpToEpoch >= cmd.PlacementEpoch:"}},
		CaughtBy: []string{"TestAgentRetiresATombstonedEnvironmentAgain"}},
	{Name: "the registration's restore generation does not fence a retire", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "\tfence := t.restoreGeneration\n", To: "\tfence := int64(0)\n"}},
		CaughtBy: []string{"TestAgentNeverRetiresBelowTheRegistrationsRestoreGeneration"},
		Cause:    "want one defer of"},
	{Name: "a cell the environment moved out of defers its retire", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "case cmd.PlacementEpoch > reg.Spec.Epoch && cmd.Kind != cellapi.CommandRetire:", To: "case cmd.PlacementEpoch > reg.Spec.Epoch:"}},
		CaughtBy: []string{"TestAgentRetiresACellTheEnvironmentMovedOutOf"},
		Cause:    "want one confirmation of the retirement"},
	{Name: "a retirement is confirmed on another route", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "\t\tcase o.retired:\n", To: "\t\tcase false && o.retired:\n"}},
		CaughtBy: []string{"TestAgentConfirmsTheRetirementOfAnEnvironmentItNeverHeld"}},
	{Name: "a deletion's retire is taken without a tombstone", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "if t.tombstone == nil || t.tombstone.DeletedUpToEpoch < cmd.PlacementEpoch {", To: "if false && (t.tombstone == nil || t.tombstone.DeletedUpToEpoch < cmd.PlacementEpoch) {"}},
		CaughtBy: []string{"TestAgentGivesBackADeletionsRetireUntilTheTombstoneCoversItsEpoch"},
		Cause:    "want one defer of"},
	{Name: "a tombstone below the command's epoch admits the retire", Edits: []mutationtest.Edit{{File: "retire.go",
		From: "t.tombstone.DeletedUpToEpoch < cmd.PlacementEpoch {", To: "t.tombstone.DeletedUpToEpoch < 1 {"}},
		CaughtBy: []string{"TestAgentGivesBackADeletionsRetireUntilTheTombstoneCoversItsEpoch"},
		Cause:    "want one defer of"},
	{Name: "a move's retire is taken as the deletion's", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "cmd.Kind == cellapi.CommandRetire && cmd.OperationKind == operationDelete && a.cfg.Retirer != nil", To: "cmd.Kind == cellapi.CommandRetire && a.cfg.Retirer != nil"}},
		CaughtBy: []string{"TestAgentGivesBackAMovesRetire"}},
	{Name: "a record not yet Deleted confirms the retirement", Edits: []mutationtest.Edit{{File: "retire_record.go",
		From: "if rec.Phase != barrier.PhaseDeleted {", To: "if false && rec.Phase != barrier.PhaseDeleted {"}},
		CaughtBy: []string{"TestAgentConfirmsADeletionOnlyOnTheRecordTheOperatorEnded"},
		Cause:    "want it to mention"},
	{Name: "a record Deleted at an older key confirms the retirement", Edits: []mutationtest.Edit{{File: "retire_record.go",
		From: "if !ok || req.Key.internal().newerThan(k.internal()) {", To: "if !ok {"}},
		CaughtBy: []string{"TestAgentConfirmsADeletionOnlyOnTheRecordTheOperatorEnded"},
		Cause:    "want it to mention"},
	{Name: "a namespace left in the cell confirms the retirement", Edits: []mutationtest.Edit{{File: "retire_record.go",
		From: "if len(left.Items) > 0 {", To: "if false && len(left.Items) > 0 {"}},
		CaughtBy: []string{"TestAgentConfirmsADeletionOnlyOnTheRecordTheOperatorEnded"},
		Cause:    "want one defer of"},
	{Name: "the recorded retirement is not the one under way", Edits: []mutationtest.Edit{{File: "retire_record.go",
		From: "\treturn retireKey(rec.Extra)\n", To: "\t_, _, err = retireKey(rec.Extra)\n\treturn Key{}, false, err\n"}},
		CaughtBy: []string{"TestAgentConfirmsADeletionOnlyOnTheRecordTheOperatorEnded"}},
	{Name: "the agent hashes the snapshot as it travels", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "cellapi.SnapshotDigest(cmd.SnapshotEncoding, cmd.Snapshot)", To: "cellapi.SnapshotDigest(cellapi.SnapshotEncodingIdentity, cmd.Snapshot)"}},
		CaughtBy: []string{"TestAgentWritesAGzipSnapshotAsItCameAndAcknowledgesItsCanonicalDigest"}, Cause: "does not match its digest"},
	{Name: "the agent acknowledges the digest of the release as it is held", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "return cellapi.StoredSnapshotDigest(r.Spec.Snapshot)", To: "return cellapi.SnapshotDigest(cellapi.SnapshotEncodingIdentity, r.Spec.Snapshot)"}},
		CaughtBy: []string{"TestAgentWritesAGzipSnapshotAsItCameAndAcknowledgesItsCanonicalDigest"}, Cause: "acknowledgement {"},
	{Name: "the agent writes bytes that read in another encoding", Edits: []mutationtest.Edit{{File: "agent.go",
		From: "case cellapi.StoredSnapshotEncoding(cmd.Snapshot) != cmd.SnapshotEncoding:", To: "case false:"}},
		CaughtBy: []string{"TestAgentWritesAGzipSnapshotAsItCameAndAcknowledgesItsCanonicalDigest"}, Cause: "read as encoding"},
	{Name: "the reporter reports the digest of the release as it is held", Edits: []mutationtest.Edit{{File: "reporter.go",
		From: "held, err := releaseDigest(rel)", To: "held, err := cellapi.SnapshotDigest(cellapi.SnapshotEncodingIdentity, rel.Spec.Snapshot)"}},
		CaughtBy: []string{"TestReporterReportsTheCanonicalDigestOfAGzipRelease"}, Cause: "want the canonical bytes'"},
}

func TestMutationsAreCaught(t *testing.T) {
	// The agent's tests share one API server per run; one mutant at a time keeps the runs
	// from competing for the runner's CPUs.
	mutationtest.RunWith(t, mutationtest.Config{Parallel: 1}, mutants)
}
