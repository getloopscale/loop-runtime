// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package englishonly

import (
	"strings"
	"testing"
)

// The Portuguese fixtures below are exempt through exemptFiles, so the gate that
// scans this repository skips them while the tests still receive Portuguese.

func TestClassify_FlagsUnaccentedPortugueseProse(t *testing.T) {
	line := "# o gate nao roda aqui porque isso ja foi medido" // english-only: fixture must be Portuguese to exercise the detector
	if got := Classify(line); !got.Portuguese {
		t.Fatalf("Classify(%q) = %+v, want Portuguese", line, got)
	}
}

func TestClassify_FlagsASingleAccentedPortugueseWord(t *testing.T) {
	line := "// Closes #37 cenário 4." // english-only: fixture must be Portuguese to exercise the detector
	if got := Classify(line); !got.Portuguese {
		t.Fatalf("Classify(%q) = %+v, want Portuguese", line, got)
	}
}

func TestClassify_FlagsTheApostropheStandInForAnAccent(t *testing.T) {
	line := "// e' o que o runbook pede, e so' isso" // english-only: fixture must be Portuguese to exercise the detector
	if got := Classify(line); !got.Portuguese {
		t.Fatalf("Classify(%q) = %+v, want Portuguese", line, got)
	}
}

func TestClassify_PassesEnglishProse(t *testing.T) {
	for _, line := range []string{
		"// The gate refuses a chart that renders nothing, and says which one.",
		"# Do not run this on main; a sweep over no files is not a pass.",
		"It is a matter of when, not if: the lock is taken inside the transaction.",
	} {
		if got := Classify(line); got.Portuguese {
			t.Errorf("Classify(%q) = %+v, want English", line, got)
		}
	}
}

func TestClassify_IgnoresIdentifiersPathsAndURLs(t *testing.T) {
	for _, line := range []string{
		"\tja, _ := json.Marshal(a)",
		"see https://example.com/nao/isso/aqui/depois for the rest",
		"cp infra/cenario-a/nao_existe.yaml /tmp/essa-pasta/",
		"	naoExiste := isso_aqui(depoisDisso)",
		"run `uma coisa que nao existe` against the cluster",
		"clean := \"could not apply the configuration — café, naïve\"",
	} {
		if got := Classify(line); got.Portuguese {
			t.Errorf("Classify(%q) = %+v, want not Portuguese", line, got)
		}
	}
}

func TestClassify_ReportsTheWordsThatDecided(t *testing.T) {
	line := "# isso nao existe" // english-only: fixture must be Portuguese to exercise the detector
	got := Classify(line)
	if !strings.Contains(strings.Join(got.Evidence, ","), "nao") {
		t.Fatalf("evidence %v does not name the word that decided", got.Evidence)
	}
}

func TestScanFile_RegisteredFileIsExempt(t *testing.T) {
	exemptFiles["a.go"] = "dashboard copy rendered in the Portuguese UI"
	defer delete(exemptFiles, "a.go")
	findings, exempted, ok := ScanFile("a.go", "package a\n\nvar hint = \"Coletando dados agora, isso demora\"\n")
	if !ok {
		t.Fatal("content was not parsed")
	}
	if len(findings) != 0 || exempted != 1 {
		t.Fatalf("findings = %+v, exempted = %d; want the registered file kept", findings, exempted)
	}
}

func TestScanFile_GoStringIsReadAndGoCommentIsNot(t *testing.T) {
	src := "package a\n\n// isso nao existe mais\nvar hint = \"isso nao existe mais\"\n"
	findings, _, ok := ScanFile("a.go", src)
	if !ok {
		t.Fatal("content was not parsed")
	}
	if len(findings) != 1 || findings[0].Line != 4 || findings[0].Kind != KindPortuguese {
		t.Fatalf("findings = %+v, want only the string on line 4", findings)
	}
}

func TestScanFile_FilesWithoutATokenizerAreNotRead(t *testing.T) {
	findings, _, ok := ScanFile("infra/scripts/x.sh", "# isso nao existe mais\necho isso nao existe mais\n")
	if !ok {
		t.Fatal("content was not parsed")
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: shell has no tokenizer here, so only its path is judged", findings)
	}
}

func TestScanFile_PortugueseLineIsAFindingWithItsLineNumber(t *testing.T) {
	src := "first: line in English\nsecond: isso nao existe mais\n"
	findings, _, ok := ScanFile("taskfiles/x.yml", src)
	if !ok {
		t.Fatal("content was not parsed")
	}
	if len(findings) != 1 || findings[0].Line != 2 || findings[0].Kind != KindPortuguese {
		t.Fatalf("findings = %+v, want one Portuguese finding on line 2", findings)
	}
}
