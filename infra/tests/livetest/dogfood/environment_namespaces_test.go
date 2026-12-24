// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"strings"
	"testing"
)

const namespaceLabelsPath = `jsonpath={.metadata.labels.runtime\.getloopscale\.com/project}{"/"}{.metadata.labels.runtime\.getloopscale\.com/environment}{"/"}{.metadata.deletionTimestamp}`

func TestFindEnvironmentNamespaceReadsTheCellAndTheLabels(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-0 get namespace ns --ignore-not-found -o " + namespaceLabelsPath: "",
		"--context cell-1 get namespace ns --ignore-not-found -o " + namespaceLabelsPath: "split/x-y/",
	})

	got, found, err := FindEnvironmentNamespace(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns")
	if err != nil || !found {
		t.Fatalf("FindEnvironmentNamespace = %+v, %v, %v", got, found, err)
	}
	if got != (EnvironmentNamespace{Cell: "cell-1", Project: "split", Environment: "x-y"}) {
		t.Errorf("got %+v, want cell-1 with project split and environment x-y", got)
	}
}

// A namespace whose deletion has begun is still found, and reported as terminating: a
// check that it survived must not pass while it is going.
func TestFindEnvironmentNamespaceReportsATerminatingNamespace(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-0 get namespace ns --ignore-not-found -o " + namespaceLabelsPath: "split/x-y/2026-12-24T16:00:00Z",
	})

	got, found, err := FindEnvironmentNamespace(context.Background(), kubectl, []string{"cell-0"}, "ns")
	if err != nil || !found {
		t.Fatalf("FindEnvironmentNamespace = %+v, %v, %v", got, found, err)
	}
	if !got.Terminating || got.Environment != "x-y" {
		t.Errorf("got %+v, want x-y reported as terminating", got)
	}
}

func TestFindEnvironmentNamespaceReportsANamespaceNoCellHolds(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-0 get namespace ns --ignore-not-found -o " + namespaceLabelsPath: "",
	})

	_, found, err := FindEnvironmentNamespace(context.Background(), kubectl, []string{"cell-0"}, "ns")
	if err != nil || found {
		t.Fatalf("found = %v, err = %v; want not found and no error", found, err)
	}
}

// A cell whose API does not answer is an error, never a cell without the namespace: the
// journey would otherwise read a deleted namespace into a cell it could not see.
func TestFindEnvironmentNamespaceFailsOnACellItCannotRead(t *testing.T) {
	kubectl := answeringKubectl(map[string]string{
		"--context cell-0 get namespace ns --ignore-not-found -o " + namespaceLabelsPath: "",
	})

	_, _, err := FindEnvironmentNamespace(context.Background(), kubectl, []string{"cell-0", "cell-1"}, "ns")
	if err == nil || !strings.Contains(err.Error(), "cell-1") {
		t.Fatalf("err = %v, want one that names cell-1", err)
	}
}
