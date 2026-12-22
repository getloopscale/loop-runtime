// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// workflowList is the answer of `kubectl get workflows -o json` with one Workflow whose
// clone step ran once per entry of objects, each attempt given digest and that object.
func workflowList(digest string, objects ...string) string {
	nodes := []string{`"n-build":{"displayName":"build-apps","inputs":{"parameters":[{"name":"source-object","value":"not-a-clone-step"}]}}`}
	for i, object := range objects {
		nodes = append(nodes, `"n-clone-`+string(rune('a'+i))+`":{"displayName":"clone-repo(`+string(rune('0'+i))+`)","inputs":{"parameters":[`+
			`{"name":"tenant-id","value":"tn-1"},{"name":"source-digest","value":"`+digest+`"},{"name":"source-object","value":"`+object+`"},{"name":"source-size","value":"3761"}]}}`)
	}
	return `{"items":[{"metadata":{"name":"wf-1"},"status":{"nodes":{` + strings.Join(nodes, ",") + `}}}]}`
}

// twoWorkflows is a list of two Workflows whose clone steps both name one archive.
func twoWorkflows() string {
	item := strings.TrimSuffix(strings.TrimPrefix(workflowList("39da", "d5e8"), `{"items":[`), `]}`)
	return `{"items":[` + item + `,` + item + `]}`
}

func TestBuildSourceOf_ReadsTheArchiveTheCloneStepWasGiven(t *testing.T) {
	var calls []string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return workflowList("39da", "d5e8"), nil
	}

	got, err := BuildSourceOf(context.Background(), kubectl, "build", "build-0b00")

	if err != nil || got != (BuildSource{Digest: "39da", Object: "d5e8"}) {
		t.Fatalf("BuildSourceOf = %+v, %v; want digest 39da and object d5e8", got, err)
	}
	want := "--context build -n argo get workflows -l runtime.getloopscale.com/build-id=build-0b00 -o json"
	if len(calls) != 1 || calls[0] != want {
		t.Errorf("kubectl ran with %q, want %q", calls, want)
	}
}

func TestBuildSourceOf_AcceptsRetriesOfTheCloneStepOnTheSameArchive(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return workflowList("39da", "d5e8", "d5e8"), nil }

	if got, err := BuildSourceOf(context.Background(), kubectl, "build", "b"); err != nil || got.Object != "d5e8" {
		t.Fatalf("BuildSourceOf = %+v, %v; want object d5e8", got, err)
	}
}

func TestBuildSourceOf_RefusesWhatDoesNotNameOneArchive(t *testing.T) {
	for name, answer := range map[string]string{
		"no workflow":                 `{"items":[]}`,
		"two workflows":               twoWorkflows(),
		"no clone step yet":           workflowList("39da"),
		"retries on another archive":  workflowList("39da", "d5e8", "aaaa"),
		"a clone step with no object": workflowList("39da", ""),
		"an answer that is not JSON":  `not json`,
	} {
		t.Run(name, func(t *testing.T) {
			kubectl := func(context.Context, ...string) (string, error) { return answer, nil }
			if got, err := BuildSourceOf(context.Background(), kubectl, "build", "b"); err == nil {
				t.Fatalf("BuildSourceOf = %+v with no error", got)
			}
		})
	}
}

func TestBuildSourceOf_NamesTheVariableWhenNoBuildContextIsSet(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "", errors.New("must not run") }

	if _, err := BuildSourceOf(context.Background(), kubectl, "", "b"); err == nil || !strings.Contains(err.Error(), BuildContextEnv) {
		t.Fatalf("err = %v, want it to name %s", err, BuildContextEnv)
	}
}
