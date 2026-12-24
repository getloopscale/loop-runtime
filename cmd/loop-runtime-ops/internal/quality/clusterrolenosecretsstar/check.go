// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package clusterrolenosecretsstar is the Go home for the
// cluster-role-no-secrets-star quality gate (T5.15 of plan
// 2026-06-02-openbao-adoption v1.3).
//
// Closes deep review finding #1 and #1374: a cluster-wide grant on Secrets
// or ConfigMaps lets the holder read every credential on the cluster.
//
// The gate walks every `templates/clusterrole.yaml` under `charts/` and
// `infra/helm/` and fails on any ClusterRole rule whose apiGroups include the
// core group ("" or "*") and whose resources include `secrets`, `configmaps`
// or "*". No enclosing template block makes such a rule acceptable: every
// branch of a conditional is audited, because any branch can be the one that
// renders. The rbac.legacyClusterWideSecrets guard it used to accept let the
// loop-runtime-api chart ship the grant on by default (#1374).
//
// Scope: files named clusterrole.yaml only. A ClusterRole in another template is
// not read, and two such grants exist (#1409); the PASS line says so.
//
// Template action lines are blanked and template expressions inside a line
// are replaced by a placeholder, so the file parses as YAML with its own line
// numbers. Every occurrence of a key is read, so both branches of a
// conditional are audited. An action alone on a line that writes YAML
// (toYaml, include) leaves a marker key: a rule, a rules list or a document it
// lands in cannot be audited from the file, and is an error, never a clean
// result.
package clusterrolenosecretsstar

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// Config tells Check which repo to scan.
type Config struct {
	RepoRoot string
}

// Outcome is the gate result.
type Outcome struct {
	Pass bool
	Hits []Hit
}

// Verdict is Pass when the check passed and Fail otherwise.
func (o Outcome) Verdict() verdict.Verdict { return verdict.FromPass(o.Pass) }

// Hit is a single violation location.
type Hit struct {
	File       string
	Line       int
	Resources  string
	Reason     string
	Suggestion string
}

var scanDirs = []string{"charts", "infra/helm"}

// actionLineRe matches a line that holds template actions only, such as
// `{{- if .Values.x }}` or `{{- include "x" . | nindent 4 }}`.
var actionLineRe = regexp.MustCompile(`^\s*(\{\{.*?\}\}\s*)+$`)

// controlActionRe matches an action that writes nothing: a conditional, a loop,
// a scope, a definition, a comment, a variable or a failure. Any other action
// alone on a line writes YAML the file does not show.
var controlActionRe = regexp.MustCompile(`^\{\{-?\s*(if\b|else\b|end\b|range\b|with\b|define\b|/\*|\$[A-Za-z_][A-Za-z0-9_]*\s*:?=|fail\b)`)

// actionRe matches one template action.
var actionRe = regexp.MustCompile(`\{\{.*?\}\}`)

// indentRe reads the indentation an action asks for with nindent or indent.
var indentRe = regexp.MustCompile(`\bn?indent\s+(\d+)`)

// writtenKeyPrefix names the key that stands in for YAML an action writes. A
// rule or a document holding one cannot be audited.
const writtenKeyPrefix = "TEMPLATE_WRITES_HERE_"

// expressionRe matches one template expression inside a line.
var expressionRe = regexp.MustCompile(`\{\{.*?\}\}`)

// templatedPlaceholder replaces a template expression inside a value.
const templatedPlaceholder = "TEMPLATED"

// guardedResources are the core resources no ClusterRole may grant.
var guardedResources = []string{"secrets", "configmaps", "*"}

// Check scans the configured RepoRoot and returns an Outcome.
func Check(cfg Config) (Outcome, error) {
	if cfg.RepoRoot == "" {
		return Outcome{}, fmt.Errorf("clusterrolenosecretsstar: empty RepoRoot")
	}

	var out Outcome
	for _, dir := range scanDirs {
		abs := filepath.Join(cfg.RepoRoot, dir)
		if _, statErr := os.Stat(abs); os.IsNotExist(statErr) {
			continue // scan dir legitimately absent — nothing to scan
		}
		// FIX-2 (M24, ADR-M24-3): fail-CLOSED — capture + propagate the walk error.
		walkErr := filepath.Walk(abs, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || filepath.Base(path) != "clusterrole.yaml" {
				return nil
			}
			rel, _ := filepath.Rel(cfg.RepoRoot, path)
			hits, err := scanFile(path, rel)
			if err != nil {
				// Fail closed: a template the gate could not read is a
				// template nobody audited, never a clean one.
				return fmt.Errorf("scan %s: %w", rel, err)
			}
			out.Hits = append(out.Hits, hits...)
			return nil
		})
		if walkErr != nil {
			return out, fmt.Errorf("scan %s: %w", dir, walkErr)
		}
	}
	out.Pass = len(out.Hits) == 0
	return out, nil
}

// scanFile parses one clusterrole.yaml and reports every ClusterRole rule
// that grants a guarded core resource.
func scanFile(absPath, relPath string) ([]Hit, error) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(untemplate(raw)))
	var hits []Hit
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return hits, nil
			}
			return nil, fmt.Errorf("parse: %w", err)
		}
		docHits, err := scanDocument(&doc, relPath)
		if err != nil {
			return nil, err
		}
		hits = append(hits, docHits...)
	}
}

// untemplate blanks template action lines and replaces template expressions
// inside a line, keeping every line where it was.
func untemplate(raw []byte) []byte {
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if actionLineRe.MatchString(line) {
			lines[i] = ""
			for _, action := range actionRe.FindAllString(line, -1) {
				if controlActionRe.MatchString(action) {
					continue
				}
				// The action writes YAML. A key in its place keeps the file
				// parsing where the output is a mapping entry (labels), and
				// makes the rule or the rules list it lands in unreadable.
				indent := len(line) - len(strings.TrimLeft(line, " "))
				if m := indentRe.FindStringSubmatch(action); m != nil {
					indent, _ = strconv.Atoi(m[1])
				}
				lines[i] = fmt.Sprintf("%s%s%d: x", strings.Repeat(" ", indent), writtenKeyPrefix, i+1)
				break
			}
			continue
		}
		lines[i] = expressionRe.ReplaceAllString(line, templatedPlaceholder)
	}
	return []byte(strings.Join(lines, "\n"))
}

// scanDocument audits one YAML document. A document without a kind is read as
// a ClusterRole: it sits in a file named clusterrole.yaml, and skipping it
// would be the fail-open choice.
func scanDocument(doc *yaml.Node, relPath string) ([]Hit, error) {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil
	}
	for _, kind := range mappingValues(root, "kind") {
		if kind.Value != "ClusterRole" {
			return nil, nil
		}
	}
	if line := writtenKey(root); line != 0 {
		return nil, fmt.Errorf("line %d: the template writes this ClusterRole's top level, which cannot be audited", line)
	}
	var hits []Hit
	// Every occurrence of a key is read: the branches of a conditional leave one
	// each, and any of them can be the one that renders.
	for _, rules := range mappingValues(root, "rules") {
		if rules.Kind != yaml.SequenceNode {
			return nil, fmt.Errorf("line %d: rules is not a list the gate can read", rules.Line)
		}
		ruleHits, err := scanRules(rules, relPath)
		if err != nil {
			return nil, err
		}
		hits = append(hits, ruleHits...)
	}
	return hits, nil
}

// scanRules audits one rules list.
func scanRules(rules *yaml.Node, relPath string) ([]Hit, error) {
	var hits []Hit
	for _, rule := range rules.Content {
		if rule.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("line %d: a rule is produced by the template and cannot be audited", rule.Line)
		}
		if line := writtenKey(rule); line != 0 {
			return nil, fmt.Errorf("line %d: the template writes part of this rule, which cannot be audited", line)
		}
		var groups []string
		for _, node := range mappingValues(rule, "apiGroups") {
			list, err := stringList(node)
			if err != nil {
				return nil, fmt.Errorf("line %d: apiGroups: %w", rule.Line, err)
			}
			groups = append(groups, list...)
		}
		if !slices.Contains(groups, "") && !slices.Contains(groups, "*") {
			continue
		}
		for _, resourcesNode := range mappingValues(rule, "resources") {
			resources, err := stringList(resourcesNode)
			if err != nil {
				return nil, fmt.Errorf("line %d: resources: %w", rule.Line, err)
			}
			hits = append(hits, guardedHits(resources, resourcesNode.Line, relPath)...)
		}
	}
	return hits, nil
}

// guardedHits reports each guarded resource of one resources list.
func guardedHits(resources []string, line int, relPath string) []Hit {
	var hits []Hit
	for _, res := range resources {
		if !slices.Contains(guardedResources, res) {
			continue
		}
		hits = append(hits, Hit{
			File:      relPath,
			Line:      line,
			Resources: res,
			Reason: fmt.Sprintf(
				"ClusterRole grants %s in the core group cluster-wide, which reads or writes every credential on the cluster (deep review finding #1, #1374)",
				res),
			Suggestion: "grant the Secrets the code uses in a namespaced Role in the namespace that holds them, with resourceNames where the names are fixed",
		})
	}
	return hits
}

// mappingValues returns the value node of every occurrence of key in a mapping.
func mappingValues(m *yaml.Node, key string) []*yaml.Node {
	var out []*yaml.Node
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			out = append(out, m.Content[i+1])
		}
	}
	return out
}

// writtenKey returns the line of a key that stands in for YAML a template
// action writes into this mapping, or 0.
func writtenKey(m *yaml.Node) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if strings.HasPrefix(m.Content[i].Value, writtenKeyPrefix) {
			return m.Content[i].Line
		}
	}
	return 0
}

// stringList reads a list of scalars. A missing list is empty; a templated
// value is an error, because the gate cannot know what it renders to.
func stringList(n *yaml.Node) ([]string, error) {
	if n == nil {
		return nil, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("not a list the gate can read")
	}
	out := make([]string, 0, len(n.Content))
	for _, item := range n.Content {
		if item.Kind != yaml.ScalarNode || strings.Contains(item.Value, templatedPlaceholder) {
			return nil, fmt.Errorf("line %d: an entry is produced by the template and cannot be audited", item.Line)
		}
		out = append(out, item.Value)
	}
	return out, nil
}

// FormatOutcome renders the outcome for CLI output.
func FormatOutcome(out Outcome) string {
	var sb strings.Builder
	if out.Pass {
		sb.WriteString("cluster-role-no-secrets-star: PASS\n")
		sb.WriteString("  No templates/clusterrole.yaml grants secrets or configmaps in the core group (ClusterRoles in other files are not read, #1409).\n")
		return sb.String()
	}
	sb.WriteString("cluster-role-no-secrets-star: FAIL\n")
	for _, h := range out.Hits {
		fmt.Fprintf(&sb, "  %s:%d — %s\n", h.File, h.Line, h.Reason)
		fmt.Fprintf(&sb, "    Resource grant: %s\n", h.Resources)
		fmt.Fprintf(&sb, "    Suggestion: %s\n", h.Suggestion)
	}
	return sb.String()
}
