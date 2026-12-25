// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package platform_test

import (
	"testing"

	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The negative controls of the live CA of an Argo CD cluster Secret: each mutant breaks one
// guard and names the tests that must fail.
var mutants = []mutationtest.Mutant{
	{Name: "a failed fetch writes the kubeconfig CA over the live CA of the same kubeconfig", Edits: []mutationtest.Edit{
		{File: "clustercredential_controller.go", From: "\t\t\tif caSource == caSourceFallback {\n", To: "\t\t\tif false {\n"}},
		CaughtBy: []string{"TestFailedCAFetchKeepsTheLiveCAOfTheSameKubeconfig"}},
	{Name: "the snapshot a live CA was fetched for is not recorded", Edits: []mutationtest.Edit{
		{File: "clustercredential_controller.go", From: "\t\t\t\targoSecret.Annotations[constants.AnnotationLiveCASnapshot] = snapshotDigest\n", To: ""}},
		CaughtBy: []string{"TestFailedCAFetchKeepsTheLiveCAOfTheSameKubeconfig"}},
	{Name: "a live CA is kept over a new kubeconfig", Edits: []mutationtest.Edit{
		{File: "clustercredential_controller.go", From: "\tif s.Annotations[constants.AnnotationLiveCASnapshot] != snapshotDigest {\n", To: "\tif s.Annotations[constants.AnnotationLiveCASnapshot] == \"\" {\n"}},
		CaughtBy: []string{"TestFailedCAFetchUsesANewKubeconfigOverAnOlderLiveCA"}},
}

func TestMutationsAreCaught(t *testing.T) {
	mutationtest.Run(t, mutants)
}
