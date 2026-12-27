// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// OpenAI shuts gpt-4o-mini down on 2027-01-14 and names gpt-6-luna as its replacement
// (#1611). looptrace's judge (the trace copilot, experiment runs and LLM-judge evaluators)
// stops answering on that day if a deployed environment still asks for the old model.
const shutDownOpenAIModel = "gpt-4o-mini"

func TestHelmfileValuesNameNoShutDownOpenAIModel(t *testing.T) {
	root := filepath.Join(repoRoot(), "infra", "helmfile", "values")
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), shutDownOpenAIModel) {
			rel, _ := filepath.Rel(repoRoot(), path)
			found = append(found, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Errorf("%s is shut down on 2027-01-14, but these values files name it: %v", shutDownOpenAIModel, found)
	}
}

func TestLooptraceJudgeModelIsGpt6LunaOnStagingAndPreprod(t *testing.T) {
	for _, env := range []string{"staging", "preprod"} {
		t.Run(env, func(t *testing.T) {
			path := filepath.Join(repoRoot(), "infra", "helmfile", "values", env, "looptrace.yaml.gotmpl")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// The env block holds no template expressions, so it parses as YAML on its own.
			text := string(data)
			start := strings.Index(text, "\nenv:\n")
			end := strings.Index(text, "\nsecretEnv:")
			if start < 0 || end < start {
				t.Fatalf("%s has no env: block followed by secretEnv:", path)
			}
			var values struct {
				Env map[string]string `json:"env"`
			}
			if err := yaml.Unmarshal([]byte(text[start+1:end]), &values); err != nil {
				t.Fatalf("parse the env block of %s: %v", path, err)
			}
			if got := values.Env["LOOPTRACE_JUDGE_MODEL"]; got != "gpt-6-luna" {
				t.Errorf("LOOPTRACE_JUDGE_MODEL = %q, want gpt-6-luna", got)
			}
			if got := values.Env["LOOPTRACE_JUDGE_BASE_URL"]; got != "https://api.openai.com/v1" {
				t.Errorf("LOOPTRACE_JUDGE_BASE_URL = %q, want https://api.openai.com/v1", got)
			}
		})
	}
}
