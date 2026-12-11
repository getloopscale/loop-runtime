// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package alertrunbooks implements the T5.8 gate: every PrometheusRule alert
// must carry a runbook_url (or legacy runbook:) annotation so Alertmanager can
// link operators to recovery docs.
//
// Plan T5.3 of 2026-05-22-shell-script-strategic-plan v1.3:
// replaces infra/scripts/check_alert_runbooks.sh (which embedded a python3
// heredoc). Pure-Go (file read + regexp) — no external CLI. (The "helm" in the
// rules-dir path is a directory name, not a helm invocation.)
package alertrunbooks

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// DefaultRulesDir holds the PrometheusRule manifests, relative to repo root.
//
// Kept for compatibility: it is the historical directory and is still the first in the
// list. What gets scanned is `DefaultRulesDirs`.
const DefaultRulesDir = "infra/helm/monitoring/manifests"

// DefaultRulesDirs are ALL the directories where alerts actually live (B-164).
//
// Until 2026-08-19 the gate scanned only the first. Measured on that date: the tree has
// **233** alerts and it looked at **110** — 47%. And the two `admission-policies` ones are
// precisely where 22 of the 23 `runbook_url` annotations live, so the unscanned half held
// almost all the evidence this gate exists to check.
//
// `charts/` is not only what ArgoCD delivers: charts/loop-runtime-admission-policies is also the
// chart Helmfile installs on core and every cell. Its bootstrap copy under
// infra/helm/admission-policies was listed here too until it was deleted — scanning two
// identical copies scanned every admission alert twice.
var DefaultRulesDirs = []string{
	"infra/helm/monitoring/manifests",
	"charts/loop-runtime-monitoring/templates",
	"charts/loop-runtime-admission-policies/templates",
}

// runbookLookahead is the per-alert-block window scanned for a runbook
// annotation (matches the bash `blk[:1500]`).
const runbookLookahead = 1500

var (
	alertSplitRe = regexp.MustCompile(`\n\s*- alert:`)
	alertNameRe  = regexp.MustCompile(`^\s*([A-Za-z0-9_]+)`)
)

// DefaultExceptionList are pre-T5.8-baseline alerts permitted without a runbook.
var DefaultExceptionList = []string{
	"PulumiOrphanStackDetected", "GiteaAuthLatencyHigh", "ArgoWorkflowQuotaExceeded",
	"HPAAtMaxReplicas", "PVCPendingSustained", "TenantReconcileBacklog",
	"BuildFailureRateHigh", "LoopRuntimeQueueSlow", "LoopRuntimeDeployFailureRate",
	"LoopRuntimeLockContention", "LoopRuntimeSyncSlow", "LoopRuntimeBuildQueueSlow",
	"LoopRuntimeTempoStorageHigh", "LoopRuntimeCollectorExportErrors",
}

// Config drives the gate.
type Config struct {
	Root          string
	RulesDir      string   // a single directory (compat); empty uses RulesDirs
	RulesDirs     []string // default DefaultRulesDirs (relative to Root)
	ExceptionList []string // default DefaultExceptionList
}

// Outcome captures the result.
type Outcome struct {
	Pass bool
	// Violations are SITES in violation, in the form "<dir>/<file>:<alert>".
	//
	// The directory has been part of the key since 2026-09-06 (B-067) and the reason is
	// measured: 9 of the alert files exist TWICE in the tree — one copy in `infra/helm/...`
	// and the mirrored copy in `charts/...` that ArgoCD delivers to tenants. With the key
	// being only the basename, those 9 pairs produced IDENTICAL lines: the report said
	// `policy-controller-alerts.yaml:LoopRuntimePolicyControllerDown` twice without saying which
	// one to open, and fixing one copy left the other failing with the same line —
	// indistinguishable from the work that had just been done.
	Violations []string
	// ViolatingAlertNames holds the name of each alert in violation, in site order, so
	// that `DistinctAlerts` can separate "how many alerts" from "how many places".
	ViolatingAlertNames []string
	// DirsScanned counts how many rules directories actually existed. Zero is a failure:
	// it is the difference between "no alert without a runbook" and "no alert looked at".
	DirsScanned int
}

// Verdict is Pass when the check passed and Fail otherwise.
func (o Outcome) Verdict() verdict.Verdict { return verdict.FromPass(o.Pass) }

// DistinctAlerts counts ALERTS, not sites. The two numbers diverge exactly when an alert
// lives in the `infra/helm` copy and in the `charts` copy — and the difference matters
// because they are different claims: "37 alerts do not tell the operator what to do" is
// runbook debt; "46 places to edit" is the size of the fix. Reporting the second number
// with the word of the first inflates the debt by 24% (measured 2026-09-06: 46 sites,
// 37 alerts).
func (o *Outcome) DistinctAlerts() int {
	seen := make(map[string]struct{}, len(o.ViolatingAlertNames))
	for _, n := range o.ViolatingAlertNames {
		seen[n] = struct{}{}
	}
	return len(seen)
}

// Check scans PrometheusRule YAMLs for alerts missing a runbook annotation.
func Check(cfg Config) *Outcome {
	root := cfg.Root
	if root == "" {
		root = "."
	}
	dirs := cfg.RulesDirs
	if len(dirs) == 0 {
		if cfg.RulesDir != "" {
			dirs = []string{cfg.RulesDir}
		} else {
			dirs = DefaultRulesDirs
		}
	}
	exc := cfg.ExceptionList
	if exc == nil {
		exc = DefaultExceptionList
	}
	excepted := make(map[string]struct{}, len(exc))
	for _, e := range exc {
		excepted[e] = struct{}{}
	}

	out := &Outcome{Pass: true}
	for _, rulesDir := range dirs {
		dir := filepath.Join(root, rulesDir)
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			// An absent directory is tolerated — test trees hold only one of them —
			// but NOT silently: `DirsScanned` counts how many existed, and zero fails.
			continue
		}
		if err != nil {
			out.Violations = append(out.Violations,
				fmt.Sprintf("%s: unreadable rules directory, not audited: %v", rulesDir, err))
			continue
		}
		out.DirsScanned++
		scanDirectory(rulesDir, dir, entries, excepted, out)
	}
	if out.DirsScanned == 0 {
		out.Pass = false
		out.Violations = append(out.Violations,
			"NO rules directory found — a scan that reaches nothing is not green")
	}
	if len(out.Violations) > 0 {
		out.Pass = false
	}
	return out
}

func scanDirectory(relDir, dir string, entries []os.DirEntry, excepted map[string]struct{}, out *Outcome) {
	for _, e := range entries {
		// The historical filter required "prometheusrule" in the name — inherited from the
		// bash script this gate replaced. Measured on 2026-08-19 (B-164): the
		// `admission-policies` alerts live in `*-alerts.yaml` (`sigstore-storage-alerts.yaml`,
		// `tenant-namespace-alerts.yaml`, …), so widening the directory scope was not
		// enough: the NAME filter kept discarding 37 alerts and 22 of the 23
		// `runbook_url` annotations in the tree.
		//
		// Accept both forms. What decides is the file declaring an alert, and both names
		// are live conventions in the repository.
		name := e.Name()
		relevant := strings.Contains(name, "prometheusrule") || strings.Contains(name, "alert")
		if e.IsDir() || !relevant || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			// An alert file nobody could read was never audited; it is not clean.
			out.Violations = append(out.Violations,
				fmt.Sprintf("%s/%s: unreadable, runbook annotations not checked: %v", relDir, e.Name(), rerr))
			continue
		}
		for _, name := range missingRunbookAlerts(string(data), excepted) {
			out.Violations = append(out.Violations, relDir+"/"+e.Name()+":"+name)
			out.ViolatingAlertNames = append(out.ViolatingAlertNames, name)
		}
	}
}

// missingRunbookAlerts returns alert names in content lacking a runbook
// annotation and not in the exception set.
func missingRunbookAlerts(content string, excepted map[string]struct{}) []string {
	var missing []string
	blocks := alertSplitRe.Split(content, -1)
	for _, blk := range blocks[1:] { // [0] is the pre-first-alert preamble
		m := alertNameRe.FindStringSubmatch(blk)
		if m == nil {
			continue
		}
		name := m[1]
		body := blk
		if len(body) > runbookLookahead {
			body = body[:runbookLookahead]
		}
		if strings.Contains(body, "runbook_url") || strings.Contains(body, "runbook:") {
			continue
		}
		if _, ok := excepted[name]; ok {
			continue
		}
		missing = append(missing, name)
	}
	return missing
}
