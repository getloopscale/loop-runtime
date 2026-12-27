// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import "testing"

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
