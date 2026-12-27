// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliveryagent_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The agent's guards of a snapshot's encoding, each broken in turn.
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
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
	})
}
