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
// numbers. A rule the template produces from values cannot be audited from
// the file, and is an error, never a clean result.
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
	if kind := mappingValue(root, "kind"); kind != nil && kind.Value != "ClusterRole" {
		return nil, nil
	}
	rules := mappingValue(root, "rules")
	if rules == nil {
		return nil, nil
	}
	if rules.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: rules is not a list the gate can read", rules.Line)
	}
	var hits []Hit
	for _, rule := range rules.Content {
		if rule.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("line %d: a rule is produced by the template and cannot be audited", rule.Line)
		}
		groups, err := stringList(mappingValue(rule, "apiGroups"))
		if err != nil {
			return nil, fmt.Errorf("line %d: apiGroups: %w", rule.Line, err)
		}
		if !slices.Contains(groups, "") && !slices.Contains(groups, "*") {
			continue
		}
		resourcesNode := mappingValue(rule, "resources")
		resources, err := stringList(resourcesNode)
		if err != nil {
			return nil, fmt.Errorf("line %d: resources: %w", rule.Line, err)
		}
		for _, res := range resources {
			if !slices.Contains(guardedResources, res) {
				continue
			}
			hits = append(hits, Hit{
				File:      relPath,
				Line:      resourcesNode.Line,
				Resources: res,
				Reason: fmt.Sprintf(
					"ClusterRole grants %s in the core group cluster-wide, which reads or writes every credential on the cluster (deep review finding #1, #1374)",
					res),
				Suggestion: "grant the Secrets the code uses in a namespaced Role in the namespace that holds them, with resourceNames where the names are fixed",
			})
		}
	}
	return hits, nil
}

// mappingValue returns the value node of key in a mapping, or nil.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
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
