// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package descriptor

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

var updateCorpus = flag.Bool("update-corpus", false, "rewrite testdata/corpus/expected.json from what Parse answers")

const corpusDir = "testdata/corpus"

// outcome is what a reader answers for one case of the corpus: the descriptor
// with its defaults, the problems, or that the file is not YAML it can read.
// loop-cli runs the same corpus and must answer the same outcome for each case.
type outcome struct {
	Valid      *Descriptor `json:"valid,omitempty"`
	Problems   []string    `json:"problems,omitempty"`
	Unreadable bool        `json:"unreadable,omitempty"`
}

func outcomeOf(t *testing.T, content []byte) outcome {
	t.Helper()
	d, err := Parse(content)
	if err == nil {
		return outcome{Valid: d}
	}
	var invalid *Error
	if !errors.As(err, &invalid) {
		t.Fatalf("Parse returned %T (%v), want *Error", err, err)
	}
	if invalid.Reason != "" {
		if !strings.HasPrefix(invalid.Reason, "is not valid YAML: ") {
			t.Fatalf("a refusal without problems must say the YAML is unreadable, got %q", invalid.Reason)
		}
		return outcome{Unreadable: true}
	}
	problems := make([]string, len(invalid.Problems))
	for i, p := range invalid.Problems {
		problems[i] = p.String()
	}
	return outcome{Problems: problems}
}

func corpusFiles(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(corpusDir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	if len(files) == 0 {
		t.Fatal("the corpus is empty")
	}
	return files
}

// Every case of the corpus gets the outcome expected.json records. The same
// files and the same expected.json run in loop-cli's validator.
func TestCorpusOutcomes(t *testing.T) {
	files := corpusFiles(t)
	got := map[string]outcome{}
	for _, f := range files {
		content, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		got[filepath.Base(f)] = outcomeOf(t, content)
	}
	expectedPath := filepath.Join(corpusDir, "expected.json")
	if *updateCorpus {
		encoded, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(expectedPath, append(encoded, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(expectedPath)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]outcome
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("expected.json records %s, which the corpus does not have", name)
		}
	}
	for name, g := range got {
		w, ok := want[name]
		if !ok {
			t.Errorf("%s has no outcome in expected.json", name)
			continue
		}
		if !reflect.DeepEqual(g, w) {
			gj, _ := json.MarshalIndent(g, "", "  ")
			wj, _ := json.MarshalIndent(w, "", "  ")
			t.Errorf("%s:\ngot  %s\nwant %s", name, gj, wj)
		}
	}
}
