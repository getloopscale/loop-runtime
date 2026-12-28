// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"text/template"

	"github.com/getloopscale/loop-runtime/infra/tests/helm/chartrender"
)

// looptrace's trace copilot (Ask), its experiment runs and its LLM-judge evaluators all call
// one OpenAI-compatible provider, configured by LOOPTRACE_JUDGE_BASE_URL and
// LOOPTRACE_JUDGE_MODEL. Without them looptrace answers 503 COPILOT_DISABLED and
// RUN_DISABLED, and the console's Ask and Experiments screens cannot work. On staging the key
// is the one loopmem already reads from the platform secret, so no new secret exists.
func renderStagingLooptrace(t *testing.T) string {
	t.Helper()
	return helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "staging", "looptrace",
		"infra/helm/data-plane-service", stagingOutputs...)
}

func TestStaging_LooptraceJudgeCallsOpenAIWithGpt6Luna(t *testing.T) {
	deployment := renderedObject(t, renderStagingLooptrace(t), "Deployment", "looptrace")
	if deployment == nil {
		t.Fatal("the looptrace release renders no Deployment")
	}
	container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)

	values := map[string]any{}
	secretKeys := map[string]any{}
	for _, e := range dig(container, "env").([]any) {
		m := e.(map[string]any)
		name, _ := m["name"].(string)
		values[name] = m["value"]
		if ref := dig(m, "valueFrom", "secretKeyRef", "key"); ref != nil {
			secretKeys[name] = ref
		}
	}

	if got := values["LOOPTRACE_JUDGE_BASE_URL"]; got != "https://api.openai.com/v1" {
		t.Errorf("LOOPTRACE_JUDGE_BASE_URL = %v, want https://api.openai.com/v1", got)
	}
	if got := values["LOOPTRACE_JUDGE_MODEL"]; got != "gpt-6-luna" {
		t.Errorf("LOOPTRACE_JUDGE_MODEL = %v, want gpt-6-luna (#1611)", got)
	}
	if got := secretKeys["LOOPTRACE_JUDGE_API_KEY"]; got != "openai-api-key" {
		t.Errorf("LOOPTRACE_JUDGE_API_KEY comes from key %v of the Secret, want openai-api-key", got)
	}
}

func TestStaging_LooptraceTakesTheOpenAIKeyFromThePropertyLoopmemReads(t *testing.T) {
	es := renderedObject(t, renderStagingLooptrace(t), "ExternalSecret", "looptrace")
	if es == nil {
		t.Fatal("the looptrace release renders no ExternalSecret")
	}
	var property any
	for _, d := range dig(es, "spec", "data").([]any) {
		m := d.(map[string]any)
		if m["secretKey"] == "openai-api-key" {
			property = dig(m, "remoteRef", "property")
		}
	}
	if property != "data-plane-openai-api-key" {
		t.Errorf("openai-api-key reads property %v, want data-plane-openai-api-key (the one loopmem reads)", property)
	}
}

// OpenAI shuts gpt-4o-mini down on 2027-01-14 and names gpt-6-luna as its replacement
// (#1611). This renders the looptrace Deployment of staging and of preprod without helmfile:
// the overlay's three template expressions are filled in here, as helmfile fills them, and
// helm renders infra/helm/data-plane-service with the result.
func renderLooptraceWithoutHelmfile(t *testing.T, env string) string {
	t.Helper()
	root := repoRoot(t)
	overlay := filepath.Join(root, "infra", "helmfile", "values", env, "looptrace.yaml.gotmpl")
	src, err := os.ReadFile(overlay)
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := template.New(filepath.Base(overlay)).Option("missingkey=error").Funcs(template.FuncMap{
		"required": func(msg string, v any) (any, error) {
			if v == nil || v == "" {
				return nil, errors.New(msg)
			}
			return v, nil
		},
		"quote": func(v any) string { return strconv.Quote(fmt.Sprint(v)) },
	}).Parse(string(src))
	if err != nil {
		t.Fatalf("parse %s: %v", overlay, err)
	}
	var values bytes.Buffer
	if err := tmpl.Execute(&values, map[string]any{"Values": map[string]any{
		"platformImages": map[string]any{"registry": "registry.test/", "tags": map[string]any{"looptrace": "test"}},
		"aws":            map[string]any{"platformSecret": "platform-secret"},
	}}); err != nil {
		t.Fatalf("fill in %s: %v", overlay, err)
	}
	valuesFile := filepath.Join(t.TempDir(), "looptrace.yaml")
	if err := os.WriteFile(valuesFile, values.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "infra", "helm", "data-plane-service")
	opts, err := chartrender.NewOptions(chart, valuesFile)
	if err != nil {
		t.Fatal(err)
	}
	return chartrender.RenderTemplate(t, opts, chart, "looptrace", []string{"templates/deployment.yaml"})
}

func TestStagingAndPreprod_LooptraceDeploymentPassesGpt6LunaAsTheJudgeModel(t *testing.T) {
	for _, env := range []string{"staging", "preprod"} {
		t.Run(env, func(t *testing.T) {
			deployment := renderedObject(t, renderLooptraceWithoutHelmfile(t, env), "Deployment", "looptrace")
			if deployment == nil {
				t.Fatal("the looptrace overlay renders no Deployment")
			}
			container := dig(deployment, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
			values := map[string]any{}
			for _, e := range dig(container, "env").([]any) {
				m := e.(map[string]any)
				name, _ := m["name"].(string)
				values[name] = m["value"]
			}
			if got := values["LOOPTRACE_JUDGE_MODEL"]; got != "gpt-6-luna" {
				t.Errorf("LOOPTRACE_JUDGE_MODEL = %v, want gpt-6-luna (#1611)", got)
			}
			if got := values["LOOPTRACE_JUDGE_BASE_URL"]; got != "https://api.openai.com/v1" {
				t.Errorf("LOOPTRACE_JUDGE_BASE_URL = %v, want https://api.openai.com/v1", got)
			}
		})
	}
}
