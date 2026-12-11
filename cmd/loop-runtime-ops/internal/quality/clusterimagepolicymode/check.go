// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package clusterimagepolicymode implements the T8.6 gate: the
// admission-policies ClusterImagePolicy.mode, when set, must be 'warn' or
// 'enforce'.
//
// Plan T5.3 of 2026-05-22-shell-script-strategic-plan v1.3:
// replaces infra/scripts/check_clusterimagepolicy_mode.sh. Pure-Go (file read +
// regexp) — replaces bash awk/grep. No external CLI. (The "helm"/"cosign" in the
// default paths/comments are a values-file path + a comment, not invocations.)
package clusterimagepolicymode

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// Default locations relative to repo root.
const (
	// DefaultValuesFile is the default of the one admission-policies chart. Every
	// Helmfile cell install overrides the mode from the environment's policyMode and the
	// core install disables the policy, so this default decides only an install that
	// names no mode — which is exactly what an ArgoCD install of the published chart is.
	// It pointed at infra/helm/admission-policies/values.yaml until that copy of the
	// chart was deleted (docs/decisions.md, "One chart per bootstrap/published pair").
	DefaultValuesFile = "charts/loop-runtime-admission-policies/values.yaml"
)

var (
	clusterBlockRe = regexp.MustCompile(`^clusterImagePolicy:`)
	topLevelKeyRe  = regexp.MustCompile(`^[a-zA-Z]`)
	modeLineRe     = regexp.MustCompile(`^[[:space:]]+mode:[[:space:]]*(.+)$`)
)

// Config drives the gate.
type Config struct {
	Root       string
	ValuesFile string // default DefaultValuesFile
}

// Outcome captures the result.
type Outcome struct {
	Pass   bool
	Mode   string // "", "warn", "enforce", or other
	Reason string // human-readable explanation
}

// Verdict is Pass when the check passed and Fail otherwise.
func (o Outcome) Verdict() verdict.Verdict { return verdict.FromPass(o.Pass) }

// Check evaluates the ClusterImagePolicy.mode governance rule.
func Check(cfg Config) *Outcome {
	root := cfg.Root
	if root == "" {
		root = "."
	}
	valuesFile := orDefault(cfg.ValuesFile, DefaultValuesFile)

	data, err := os.ReadFile(filepath.Join(root, valuesFile)) // #nosec G304 -- path under the repo root
	if err != nil {
		return &Outcome{Pass: false, Reason: fmt.Sprintf("cannot read %s, so the mode was never checked: %v", valuesFile, err)}
	}

	mode := extractMode(string(data))
	switch mode {
	case "":
		return &Outcome{Pass: true, Reason: "clusterImagePolicy.mode field not present (chart upgrade in progress)"}
	case "warn":
		return &Outcome{Pass: true, Mode: mode, Reason: "mode is 'warn' (Sprint 6 default; Sprint 9 cutover pending)"}
	case "enforce":
		return &Outcome{Pass: true, Mode: mode, Reason: "mode is 'enforce'"}
	default:
		return &Outcome{Pass: false, Mode: mode, Reason: "mode must be 'warn' or 'enforce'"}
	}
}

// extractMode returns the mode value inside the clusterImagePolicy: block, or "".
func extractMode(content string) string {
	inBlock := false
	for _, line := range strings.Split(content, "\n") {
		if clusterBlockRe.MatchString(line) {
			inBlock = true
			continue
		}
		if inBlock && topLevelKeyRe.MatchString(line) {
			inBlock = false // left the block on the next top-level key
		}
		if inBlock {
			if m := modeLineRe.FindStringSubmatch(line); m != nil {
				v := strings.TrimSpace(m[1])
				v = strings.Trim(v, `"'`)
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
