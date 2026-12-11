// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package englishonly is the english-only gate: the strings, keys, values and
// names this repository versions are written in English.
//
// It reads only text a parser proves is not a comment (tokens.go): Go string
// literals and identifiers, YAML and JSON keys and values, and the components
// of every tracked path. Comments are documentation, and no gate reads
// documentation, so comments, Markdown and docs/ are out of scope.
//
// The scope is what git tracks (git ls-files), not what sits on disk. Also
// outside it: .squad/, the per-machine write root of the maintenance kit;
// generated files (a "Code generated ... DO NOT EDIT." header); binary files.
//
// Portuguese stays only where its language is a requirement (product copy,
// verbatim quotations, fixtures that must be Portuguese), registered in
// exemptions.go with a reason of at least minReasonWords words. JSON files
// that store other files' lines verbatim are registered in verbatimCaptures.
//
// Why a repository gate: the only language check was an advisory editor hook
// in a local, gitignored kit, and Portuguese had accumulated in 74 files (#380).
package englishonly

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// minReasonWords is the shortest reason a registered exemption may give.
// "quote" or "verbatim label" says that an exemption was taken, not why it is
// needed.
const minReasonWords = 5

// KindPortuguese is a string, key or value that reads as Portuguese prose.
const KindPortuguese = "portuguese"

var generatedRE = regexp.MustCompile(`(?m)^.*Code generated .* DO NOT EDIT\.`)

// generatedHeaderBytes is how far into a file the generated header is looked
// for; the Go convention puts it before the package clause.
const generatedHeaderBytes = 2048

// excludedPrefixes are repository-relative directories outside the gate.
var excludedPrefixes = []string{".squad/", "docs/"}

// excludedSuffixes are file extensions outside the gate: documentation.
var excludedSuffixes = []string{".md"}

// clusterRenameBaseline is the one tracked file today that stores other files'
// lines verbatim.
const clusterRenameBaseline = "infra/quality/snapshots/cluster-topology-naming-generic-baseline.json"

// capture is a JSON file whose values under keys are byte-for-byte copies of
// lines captured from other files. JSON has no comments, so these lines cannot
// carry an inline exemption; the registry is where their reason is written.
// Only the listed keys are exempt: the file's authored fields (notes, reasons)
// are scanned like any other line.
type capture struct {
	keys   []string
	reason string
}

var verbatimCaptures = map[string]capture{
	clusterRenameBaseline: {
		keys: []string{"content", "before", "after"},
		reason: "cluster-rename-guard asserts that each captured line still exists byte for byte; " +
			"a translated capture no longer matches the file it was taken from, so the proof would break",
	},
}

// Config configures a run.
type Config struct {
	RepoRoot string
}

// Finding is one line the gate refuses.
type Finding struct {
	Path     string
	Line     int
	Kind     string
	Evidence []string
	Text     string
}

func (f Finding) String() string {
	switch f.Kind {
	case KindPortugueseIdentifier:
		return fmt.Sprintf("%s:%d: Portuguese identifier %s (%s)", f.Path, f.Line, f.Text, strings.Join(f.Evidence, ", "))
	case KindPortuguesePath:
		return fmt.Sprintf("%s: Portuguese file or directory name (%s)", f.Path, strings.Join(f.Evidence, ", "))
	default:
		return fmt.Sprintf("%s:%d: Portuguese (%s): %s", f.Path, f.Line, strings.Join(f.Evidence, ", "), f.Text)
	}
}

// Report is the outcome of a run.
type Report struct {
	// Files counts the tracked text files scanned.
	Files int
	// Generated counts the tracked files skipped as generated.
	Generated int
	// Exempted counts files, identifiers and captured values kept by a
	// registered exemption.
	Exempted int
	// Unparsed counts YAML/JSON files the parser refused; their content is not
	// read (see tokens.go).
	Unparsed int
	Findings []Finding
}

// Verdict is Fail when any line, identifier or path is not English.
func (r Report) Verdict() verdict.Verdict { return verdict.Of(r.Findings) }

// Check scans every tracked text file under cfg.RepoRoot.
func Check(cfg Config) (Report, error) {
	var r Report
	paths, err := trackedFiles(cfg.RepoRoot)
	if err != nil {
		return r, err
	}
	judgedPaths := map[string]bool{}
	for _, rel := range paths {
		if excluded(rel) {
			continue
		}
		r.Findings = append(r.Findings, pathFindings(rel, judgedPaths)...)
		full := filepath.Join(cfg.RepoRoot, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			return r, fmt.Errorf("stat %s: %w", rel, err)
		}
		if !info.Mode().IsRegular() {
			continue // a symlink or submodule; its target is scanned where it is tracked
		}
		data, err := os.ReadFile(full)
		if err != nil {
			return r, fmt.Errorf("read %s: %w", rel, err)
		}
		if isBinary(data) {
			continue
		}
		if isGenerated(data) {
			r.Generated++
			continue
		}
		findings, exempted, parsed := scanFile(rel, data)
		if !parsed {
			r.Unparsed++
			continue
		}
		r.Files++
		r.Exempted += exempted
		r.Findings = append(r.Findings, findings...)
	}
	if r.Files == 0 {
		return r, errors.New("no tracked text file was scanned; a scan over nothing is not a pass")
	}
	return r, nil
}

// ScanFile scans one file's content as if it were tracked at rel, and returns
// its findings and how many exemptions it used. ok is false when a YAML or
// JSON file could not be parsed.
func ScanFile(rel, content string) (findings []Finding, exempted int, ok bool) {
	return scanFile(rel, []byte(content))
}

// reasonWords counts the words of an exemption reason: fields with a letter.
func reasonWords(reason string) int {
	n := 0
	for _, f := range strings.Fields(reason) {
		if strings.IndexFunc(f, unicode.IsLetter) >= 0 {
			n++
		}
	}
	return n
}

func excluded(rel string) bool {
	for _, p := range excludedPrefixes {
		if strings.HasPrefix(rel, p) {
			return true
		}
	}
	for _, s := range excludedSuffixes {
		if strings.HasSuffix(rel, s) {
			return true
		}
	}
	return false
}

func isBinary(data []byte) bool {
	return bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data)
}

func isGenerated(data []byte) bool {
	head := data
	if len(head) > generatedHeaderBytes {
		head = head[:generatedHeaderBytes]
	}
	return generatedRE.Match(head)
}

// trackedFiles lists what git tracks under root, repository-relative.
func trackedFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w: %s", root, err, strings.TrimSpace(stderr.String()))
	}
	var paths []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}
