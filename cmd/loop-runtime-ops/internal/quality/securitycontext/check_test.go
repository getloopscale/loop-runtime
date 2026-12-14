// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package securitycontext

import (
	"os"
	"path/filepath"
	"testing"
)

// chart writes files under infra/helm/<name>/ in a temp root.
func chart(t *testing.T, root, name string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, DefaultHelmDir, name, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
}

func find(o *Outcome, name string) *ChartResult {
	for i := range o.Charts {
		if o.Charts[i].Name == name {
			return &o.Charts[i]
		}
	}
	return nil
}

const conformantTmpl = `kind: Deployment
spec:
  template:
    spec:
      securityContext:
        runAsNonRoot: true
      containers:
        - securityContext:
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
            capabilities:
              drop:
                - ALL
`

func TestConformantChart(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "good", map[string]string{"templates/deploy.yaml": conformantTmpl})
	o, err := Check(Config{Root: root})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	c := find(o, "good")
	if c == nil || c.Status != "CONFORMANT" {
		t.Errorf("expected CONFORMANT, got %+v", c)
	}
	if !o.Pass {
		t.Errorf("conformant chart should pass, violations=%v", o.Violations)
	}
}

func TestNonConformantWithoutADRFails(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "bad", map[string]string{
		"templates/deploy.yaml": "kind: Deployment\nspec:\n  template:\n    spec:\n      containers: []\n",
	})
	o, err := Check(Config{Root: root})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	c := find(o, "bad")
	if c == nil || c.Status != "NON-CONFORMANT" {
		t.Errorf("expected NON-CONFORMANT, got %+v", c)
	}
	if o.Pass || len(o.Violations) != 1 || o.Violations[0] != "bad" {
		t.Errorf("expected violation [bad], got %v", o.Violations)
	}
}

// exceptions writes the exception list at its default path under root.
func exceptions(t *testing.T, root, body string) {
	t.Helper()
	p := filepath.Join(root, DefaultExceptionsPath)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

const privilegedTmpl = "kind: DaemonSet\nspec: {}\n"

func TestListedNonConformantChartPasses(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "privileged", map[string]string{"templates/deploy.yaml": privilegedTmpl})
	exceptions(t, root, "exceptions:\n  - chart: privileged\n    reason: needs host privilege\n")
	o, err := Check(Config{Root: root, Gate: true})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	c := find(o, "privileged")
	if c == nil || c.Exception != "needs host privilege" {
		t.Errorf("expected the listed reason, got %+v", c)
	}
	if !o.Pass {
		t.Errorf("a listed NON-CONFORMANT chart should pass, violations=%v", o.Violations)
	}
}

// The exception used to be the existence of ADR-securitycontext-exception.md in the
// chart. A markdown file no longer excuses anything.
func TestAMarkdownFileInTheChartIsNotAnException(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "privileged", map[string]string{
		"templates/deploy.yaml":            privilegedTmpl,
		"ADR-securitycontext-exception.md": "# ADR: this chart needs host privilege.\n",
	})
	o, err := Check(Config{Root: root, Gate: true})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if o.Pass || len(o.Violations) != 1 || o.Violations[0] != "privileged" {
		t.Errorf("expected violation [privileged], got %v", o.Violations)
	}
}

func TestAnExceptionWithoutAReasonIsAnError(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "privileged", map[string]string{"templates/deploy.yaml": privilegedTmpl})
	exceptions(t, root, "exceptions:\n  - chart: privileged\n")
	if _, err := Check(Config{Root: root, Gate: true}); err == nil {
		t.Fatal("an exception with no reason must be an error")
	}
}

func TestAnExceptionForAChartThatDoesNotExistIsAnError(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "good", map[string]string{"templates/deploy.yaml": conformantTmpl})
	exceptions(t, root, "exceptions:\n  - chart: gone\n    reason: removed long ago\n")
	if _, err := Check(Config{Root: root, Gate: true}); err == nil {
		t.Fatal("an exception naming no chart must be an error")
	}
}

// An exception outlives its reason when the chart gets hardened: the gate says so.
func TestAnExceptionForAChartThatIsNotNonConformantIsAViolation(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "good", map[string]string{"templates/deploy.yaml": conformantTmpl})
	exceptions(t, root, "exceptions:\n  - chart: good\n    reason: was privileged once\n")
	o, err := Check(Config{Root: root, Gate: true})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if o.Pass || len(o.StaleExceptions) != 1 || o.StaleExceptions[0] != "good" {
		t.Errorf("expected stale exception [good], got pass=%v stale=%v", o.Pass, o.StaleExceptions)
	}
}

func TestAnUnknownFieldInTheExceptionListIsAnError(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "privileged", map[string]string{"templates/deploy.yaml": privilegedTmpl})
	exceptions(t, root, "exceptions:\n  - chart: privileged\n    reson: typo\n")
	if _, err := Check(Config{Root: root, Gate: true}); err == nil {
		t.Fatal("a misspelled field must be an error, not a missing reason read as empty")
	}
}

func TestPartialChart(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "partial", map[string]string{
		"templates/deploy.yaml": "kind: Deployment\nspec:\n  template:\n    spec:\n      securityContext:\n        runAsNonRoot: true\n      containers:\n        - securityContext:\n            readOnlyRootFilesystem: true\n",
	})
	o, _ := Check(Config{Root: root})
	c := find(o, "partial")
	if c == nil || c.Status != "PARTIAL" {
		t.Errorf("expected PARTIAL (2/4), got %+v", c)
	}
	// PARTIAL is not a violation (only an unlisted NON-CONFORMANT chart is).
	if !o.Pass {
		t.Errorf("PARTIAL should not fail the gate, violations=%v", o.Violations)
	}
}

func TestNonPodBearingChartIsNA(t *testing.T) {
	root := t.TempDir()
	// Only a NetworkPolicy + no Chart.yaml deps + no pod fields in values → N/A.
	chart(t, root, "netpol", map[string]string{
		"templates/np.yaml": "kind: NetworkPolicy\nspec: {}\n",
		"values.yaml":       "enabled: true\n",
	})
	o, _ := Check(Config{Root: root})
	c := find(o, "netpol")
	if c == nil || c.PodBearing || c.Status != "N/A" {
		t.Errorf("expected N/A non-pod-bearing, got %+v", c)
	}
}

func TestChartYamlDependenciesIsPodBearing(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "upstream", map[string]string{
		"Chart.yaml": "name: upstream\ndependencies:\n  - name: redis\n",
	})
	o, _ := Check(Config{Root: root})
	c := find(o, "upstream")
	if c == nil || !c.PodBearing {
		t.Errorf("Chart.yaml with dependencies should be pod-bearing, got %+v", c)
	}
}

func TestValuesOverlayIsPodBearing(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "overlay", map[string]string{
		"values.yaml": "image:\n  repository: foo\nreplicas: 2\n",
	})
	o, _ := Check(Config{Root: root})
	c := find(o, "overlay")
	if c == nil || !c.PodBearing {
		t.Errorf("values overlay with pod fields should be pod-bearing, got %+v", c)
	}
}

func TestDropAllVariants(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "drops", map[string]string{
		"templates/deploy.yaml": "kind: Deployment\ncapabilities:\n  drop: [ALL]\n",
	})
	o, _ := Check(Config{Root: root})
	c := find(o, "drops")
	if c == nil || !c.DropAll {
		t.Errorf("drop: [ALL] should match, got %+v", c)
	}
}

func TestMissingHelmDirErrors(t *testing.T) {
	root := t.TempDir() // no infra/helm
	if _, err := Check(Config{Root: root}); err == nil {
		t.Error("expected error for missing helm dir")
	}
}

func TestSortedAndMultipleCharts(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "zeta", map[string]string{"templates/d.yaml": conformantTmpl})
	chart(t, root, "alpha", map[string]string{"templates/d.yaml": conformantTmpl})
	o, _ := Check(Config{Root: root})
	if len(o.Charts) != 2 || o.Charts[0].Name != "alpha" || o.Charts[1].Name != "zeta" {
		t.Errorf("charts should be sorted, got %v", o.Charts)
	}
}

// A template the gate cannot read used to be skipped by a walk whose error was
// discarded, so an unreadable file could hide the securityContext it holds and
// the chart would be judged on the rest.
func TestUnreadableTemplateIsAnError(t *testing.T) {
	root := t.TempDir()
	chart(t, root, "c", map[string]string{"templates/deploy.yaml": conformantTmpl})
	// Named to sort before deploy.yaml: once a file matches, the answer is known
	// and later files are not needed, so the unread one must come first.
	link := filepath.Join(root, DefaultHelmDir, "c", "templates", "a-unreadable.yaml")
	if err := os.Symlink(filepath.Join(root, "missing-target"), link); err != nil {
		t.Fatal(err)
	}

	if _, err := Check(Config{Root: root}); err == nil {
		t.Fatal("an unreadable template must be an error")
	}
}
