// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package main

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

const wiringTest = "TestTheTenantOperatorRegistersAnEnvironmentOfAnOperatorCellInTheCell"

// Each link from main to the cell's registry writer, broken, leaves the environment of an
// operator cell unregistered (#1799).
func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, []mutationtest.Mutant{
		{Name: "the environment controller gets no registry writer", Edits: []mutationtest.Edit{{File: "../../internal/environment/environment_controller.go",
			From: "\t\t\tRegistryWriters:  writers,\n", To: "\n"}},
			CaughtBy: []string{wiringTest}, Cause: "has no registry writer client"},
		{Name: "the registry writers are looked up outside the platform namespace", Edits: []mutationtest.Edit{{File: "main.go",
			From: "cellrouting.NewCellAwareRegistryWriterFactory(mgr.GetClient(), constants.NamespacePlatformSystem)",
			To:   "cellrouting.NewCellAwareRegistryWriterFactory(mgr.GetClient(), \"default\")"}},
			CaughtBy: []string{wiringTest}, Cause: "no ClusterCredential found with spec.cellID"},
	})
}
