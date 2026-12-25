// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package clusterrolenosecretsstar

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/qtestutil"
)

// helper: write a chart file under tmpRoot/charts/<chartName>/templates/clusterrole.yaml
func writeChart(t *testing.T, tmpRoot, chartName, content string) {
	t.Helper()
	dir := filepath.Join(tmpRoot, "charts", chartName, "templates")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "clusterrole.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestCheck_EmptyRepoRoot_Errors(t *testing.T) {
	_, err := Check(Config{RepoRoot: ""})
	if err == nil {
		t.Fatal("expected error for empty RepoRoot")
	}
}

func TestCheck_NoChartsDir_Pass(t *testing.T) {
	tmp := t.TempDir()
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Pass {
		t.Errorf("expected PASS with no chart dirs, got hits: %+v", out.Hits)
	}
}

func TestCheck_UnconditionalSecretsRule_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "bad-chart", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: bad-chart
rules:
  - apiGroups: [""]
    resources: ["secrets", "configmaps"]
    verbs: ["get", "list"]
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass {
		t.Fatal("expected FAIL for unconditional secrets rule")
	}
	// One hit per guarded resource of the rule.
	if len(out.Hits) != 2 {
		t.Fatalf("expected 2 hits (secrets, configmaps), got %d: %+v", len(out.Hits), out.Hits)
	}
	hit := out.Hits[0]
	if !strings.Contains(hit.File, "bad-chart") {
		t.Errorf("expected hit file to contain bad-chart, got %s", hit.File)
	}
	if hit.Resources != "secrets" || out.Hits[1].Resources != "configmaps" {
		t.Errorf("expected hits on secrets then configmaps, got %s and %s", hit.Resources, out.Hits[1].Resources)
	}
	if !strings.Contains(hit.Suggestion, "namespaced Role") {
		t.Errorf("expected suggestion to point at a namespaced Role, got %s", hit.Suggestion)
	}
}

// The rbac.legacyClusterWideSecrets switch made a cluster-wide grant "conditional" and the gate
// accepted it, which let the API chart ship the grant on by default (#1374). No enclosing
// block makes a cluster-wide Secret or ConfigMap grant acceptable.
func TestCheck_SecretsRuleInsideTheFormerCutoverGuard_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "guarded-chart", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: guarded-chart
rules:
  - apiGroups: ["runtime.getloopscale.com"]
    resources: ["*"]
    verbs: ["get", "list"]
  {{- if .Values.rbac.legacyClusterWideSecrets }}
  - apiGroups: [""]
    resources: ["secrets", "configmaps"]
    verbs: ["get", "list"]
  {{- end }}
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass || len(out.Hits) != 2 {
		t.Fatalf("want 2 hits for a grant inside the former cutover guard, got pass=%v hits=%+v", out.Pass, out.Hits)
	}
	if out.Hits[0].Line != 11 {
		t.Errorf("hit line = %d, want 11 (the resources line of the rule)", out.Hits[0].Line)
	}
}

func TestCheck_ConfigmapsRuleInsideTheFormerCutoverGuard_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "configmaps-chart", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  {{- if .Values.rbac.legacyClusterWideSecrets }}
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get"]
  {{- end }}
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass || len(out.Hits) != 1 || out.Hits[0].Resources != "configmaps" {
		t.Fatalf("want 1 configmaps hit, got pass=%v hits=%+v", out.Pass, out.Hits)
	}
}

// `resources: ["*"]` in the core group grants Secrets and ConfigMaps as surely as naming them.
func TestCheck_WildcardCoreResources_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "wildcard", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  - apiGroups: [""]
    resources: ["*"]
    verbs: ["get"]
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass {
		t.Fatal("want FAIL: resources [\"*\"] in the core group includes secrets")
	}
}

// `apiGroups: ["*"]` reaches the core group too.
func TestCheck_WildcardAPIGroup_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "wildgroup", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  - apiGroups: ["*"]
    resources: ["secrets"]
    verbs: ["get"]
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass {
		t.Fatal("want FAIL: apiGroups [\"*\"] includes the core group")
	}
}

// A block-style list is the same grant as a flow-style one.
func TestCheck_BlockStyleResourceList_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "blockstyle", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  - apiGroups:
      - ""
    resources:
      - pods
      - secrets
    verbs:
      - get
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass || len(out.Hits) != 1 || out.Hits[0].Resources != "secrets" {
		t.Fatalf("want 1 secrets hit for a block-style list, got pass=%v hits=%+v", out.Pass, out.Hits)
	}
}

// Secrets of another API group are not core Secrets: the gate stays precise.
func TestCheck_SecretsOfAnotherAPIGroup_PASS(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "othergroup", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  - apiGroups: ["external-secrets.io"]
    resources: ["externalsecrets", "secretstores"]
    verbs: ["get"]
  - apiGroups: ["runtime.getloopscale.com"]
    resources: ["*"]
    verbs: ["get"]
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Pass {
		t.Errorf("want PASS for rules outside the core group, got hits: %+v", out.Hits)
	}
}

// A rule the template produces from values cannot be audited from the file: fail closed.
func TestCheck_TemplatedRule_FailsClosed(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "templated", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  {{- range .Values.extraRules }}
  - {{ toYaml . }}
  {{- end }}
`)
	if _, err := Check(Config{RepoRoot: tmp}); err == nil {
		t.Fatal("want an error for a rule the gate cannot read, got nil (fail-open)")
	}
}

func TestCheck_NestedGuards_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "nested", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  {{- if .Values.rbac.create }}
  {{- if .Values.rbac.legacyClusterWideSecrets }}
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get"]
  {{- end }}
  {{- end }}
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass {
		t.Error("want FAIL: nested guards do not make a cluster-wide grant acceptable")
	}
}

func TestCheck_EveryGrantIsReported(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "mixed", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  {{- if .Values.rbac.legacyClusterWideSecrets }}
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get"]
  {{- end }}
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get"]
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass || len(out.Hits) != 2 {
		t.Fatalf("want 2 hits (secrets and configmaps), got pass=%v hits=%+v", out.Pass, out.Hits)
	}
}

func TestCheck_IgnoresOtherTemplateFiles(t *testing.T) {
	tmp := t.TempDir()
	// Put the offending content in a NON-clusterrole.yaml file — should be ignored.
	dir := filepath.Join(tmp, "charts", "decoy", "templates")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	content := `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
rules:
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["get"]
`
	if err := os.WriteFile(filepath.Join(dir, "role.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Pass {
		t.Errorf("expected PASS — Role files (not ClusterRole) should be ignored, got hits: %+v", out.Hits)
	}
}

func TestFormatOutcome_PassMessage(t *testing.T) {
	s := FormatOutcome(Outcome{Pass: true})
	if !strings.Contains(s, "PASS") {
		t.Errorf("expected PASS in formatted output, got: %s", s)
	}
}

func TestFormatOutcome_FailIncludesHitDetails(t *testing.T) {
	out := Outcome{
		Pass: false,
		Hits: []Hit{
			{File: "charts/x/templates/clusterrole.yaml", Line: 42, Resources: "secrets", Reason: "BAD", Suggestion: "FIX"},
		},
	}
	s := FormatOutcome(out)
	if !strings.Contains(s, "charts/x/templates/clusterrole.yaml:42") {
		t.Errorf("expected file:line in output, got: %s", s)
	}
	if !strings.Contains(s, "BAD") {
		t.Errorf("expected reason in output, got: %s", s)
	}
	if !strings.Contains(s, "FIX") {
		t.Errorf("expected suggestion in output, got: %s", s)
	}
}

// LIVE invariant: neither the loop-runtime-api chart (the SA deep review finding #1 and #1374
// were about) nor the four operator charts grant Secrets or ConfigMaps cluster-wide, under
// any condition. The whole-repo verdict is the gate's own output (`loop-runtime-ops quality
// cluster-role-no-secrets-star`).
func TestCheck_LIVE_PlatformChartsGrantNoClusterWideSecrets(t *testing.T) {
	root := qtestutil.Root(t)
	out, err := Check(Config{RepoRoot: root})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, h := range out.Hits {
		for _, chart := range []string{"loop-runtime-api", "loop-runtime-tenant-operator", "loop-runtime-app-operator",
			"loop-runtime-preview-operator", "loop-runtime-platform-operator"} {
			if strings.HasPrefix(h.File, filepath.Join("charts", chart)+string(filepath.Separator)) {
				t.Errorf("%s grants %s cluster-wide: %s:%d", chart, h.Resources, h.File, h.Line)
			}
		}
	}
}

// Both branches of a conditional that switches a rule's resources are audited: the
// else branch is the one a values file renders.
func TestCheck_ResourcesSwitchedByAConditional_FAIL(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "switched", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  - apiGroups: [""]
    {{- if .Values.pods }}
    resources: ["pods"]
    {{- else }}
    resources: ["configmaps"]
    {{- end }}
    verbs: ["get"]
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Pass || len(out.Hits) != 1 || out.Hits[0].Resources != "configmaps" {
		t.Fatalf("want 1 configmaps hit from the else branch, got pass=%v hits=%+v", out.Pass, out.Hits)
	}
}

// A template action that writes YAML (toYaml, include, tpl) inside rules writes rules the
// file does not show: fail closed, even when the rules around it parse.
func TestCheck_RulesWrittenByAnAction_FailsClosed(t *testing.T) {
	for name, line := range map[string]string{
		"toYaml at the list's indentation": `  {{- toYaml .Values.extraRules | nindent 2 }}`,
		"include inside a rule":            `    {{- include "extra.resources" . | nindent 4 }}`,
	} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			writeChart(t, tmp, "extra", `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get"]
`+line+"\n")
			if out, err := Check(Config{RepoRoot: tmp}); err == nil {
				t.Fatalf("want an error for rules an action writes, got nil (fail-open): %+v", out)
			}
		})
	}
}

// The labels every chart writes with include stay readable: an action that writes YAML
// outside rules is not a rule.
func TestCheck_IncludedLabels_PASS(t *testing.T) {
	tmp := t.TempDir()
	writeChart(t, tmp, "labels", `{{- if .Values.rbac.create }}
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: x
  labels:
    {{- include "x.labels" . | nindent 4 }}
rules:
  - apiGroups: [""]
    resources: ["pods"]
    verbs: ["get"]
{{- end }}
`)
	out, err := Check(Config{RepoRoot: tmp})
	if err != nil || !out.Pass {
		t.Fatalf("want PASS, got pass=%v err=%v hits=%+v", out.Pass, err, out.Hits)
	}
}
