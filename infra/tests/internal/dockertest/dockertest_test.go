// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dockertest

import (
	"slices"
	"testing"
)

func TestADeclaredTestThatReachesDockerThroughHelpersPasses(t *testing.T) {
	problems, err := Problems("testdata/declared")
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 0 {
		t.Errorf("problems = %q, want none", problems)
	}
}

func TestATestThatRunsDockerUndeclaredIsNamed(t *testing.T) {
	problems, err := Problems("testdata/undeclared")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"a_test.go:13: TestThroughAMethod runs docker and does not call dockertest.Require(t) in its body",
		"a_test.go:15: TestLooksUpTheBinary runs docker and does not call dockertest.Require(t) in its body",
	}
	slices.Sort(want)
	if !slices.Equal(problems, want) {
		t.Errorf("problems = %q, want %q", problems, want)
	}
}

func TestADeclarationWithoutDockerIsNamed(t *testing.T) {
	problems, err := Problems("testdata/stale")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a_test.go:9: TestDeclaresButRunsNothing calls dockertest.Require(t) and never runs docker"}
	if !slices.Equal(problems, want) {
		t.Errorf("problems = %q, want %q", problems, want)
	}
}

func TestDeclaredNamesTheTestsThatCallRequire(t *testing.T) {
	names, err := Declared("testdata/declared")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"TestUsesAServer"}; !slices.Equal(names, want) {
		t.Errorf("Declared = %q, want %q", names, want)
	}
}
