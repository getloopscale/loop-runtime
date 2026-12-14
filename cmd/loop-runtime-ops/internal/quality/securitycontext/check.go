// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package securitycontext implements the INF-G08 gate: audit Helm bootstrap
// charts (infra/helm/*) for securityContext compliance — runAsNonRoot,
// readOnlyRootFilesystem, drop:[ALL], allowPrivilegeEscalation:false.
//
// Plan T5.3 of 2026-05-22-shell-script-strategic-plan v1.3:
// replaces scripts/audit-security-context.sh. Pure-Go (filepath walk + regexp) —
// replaces bash grep/find. No external CLI. (The "helm" in the chart dir path
// is a directory name, not a helm invocation.)
//
// A chart that is NON-CONFORMANT but cannot be hardened is listed, with the
// reason, in DefaultExceptionsPath. The list is data the gate parses: an entry
// needs a chart that exists and a reason, and an entry for a chart that is no
// longer NON-CONFORMANT fails the gate until it is deleted.
package securitycontext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/verdict"
)

// DefaultHelmDir holds bootstrap charts, relative to repo root.
const DefaultHelmDir = "infra/helm"

// DefaultExceptionsPath lists the charts allowed to stay NON-CONFORMANT,
// relative to repo root.
const DefaultExceptionsPath = "infra/quality/security-context-exceptions.yaml"

var (
	runAsNonRootRe = regexp.MustCompile(`runAsNonRoot:[[:space:]]*true`)
	readOnlyFSRe   = regexp.MustCompile(`readOnlyRootFilesystem:[[:space:]]*true`)
	dropAllRe      = regexp.MustCompile(`drop:.*ALL|- ALL|-[[:space:]]*ALL`)
	noPrivEscRe    = regexp.MustCompile(`allowPrivilegeEscalation:[[:space:]]*false`)

	podKindRe        = regexp.MustCompile(`(?m)^kind:[[:space:]]*(Deployment|StatefulSet|DaemonSet|Job|CronJob|Pod)[[:space:]]*$`)
	chartDepsRe      = regexp.MustCompile(`(?m)^dependencies:`)
	valuesPodFieldRe = regexp.MustCompile(`(?m)^(image|replicas|resources|securityContext|persistence|podSecurityContext|containerSecurityContext|deployment):`)
)

// ChartResult is the per-chart audit row.
type ChartResult struct {
	Name           string
	PodBearing     bool
	RunAsNonRoot   bool
	ReadOnlyRootFS bool
	DropAll        bool
	NoPrivEsc      bool
	Status         string // "CONFORMANT" | "PARTIAL" | "NON-CONFORMANT" | "N/A"
	// Exception is the listed reason the chart may stay NON-CONFORMANT, or "".
	Exception string
}

// Config drives the gate.
type Config struct {
	Root    string
	HelmDir string // default DefaultHelmDir (relative to Root)
	// ExceptionsPath defaults to DefaultExceptionsPath (relative to Root). An
	// absent file lists no exception.
	ExceptionsPath string
	// Gate enforces the audit: an unlisted NON-CONFORMANT chart, or a listed
	// chart that is no longer NON-CONFORMANT, fails the run. Without it the run
	// is a report and never fails.
	Gate bool
}

// Outcome captures the result.
type Outcome struct {
	Pass       bool // true if no violation and no stale exception
	Charts     []ChartResult
	Violations []string // NON-CONFORMANT charts that are not listed
	// StaleExceptions are listed charts that are no longer NON-CONFORMANT.
	StaleExceptions []string
	// Gated records that the run enforced the audit (Config.Gate).
	Gated bool
}

// Verdict is Fail when an enforced audit found an unlisted NON-CONFORMANT chart
// or a stale exception, and Pass otherwise: a report run never fails.
func (o Outcome) Verdict() verdict.Verdict {
	if !o.Gated {
		return verdict.Pass
	}
	return verdict.FromPass(o.Pass)
}

// Check audits all charts under cfg.HelmDir.
func Check(cfg Config) (*Outcome, error) {
	root := cfg.Root
	if root == "" {
		root = "."
	}
	helmDir := cfg.HelmDir
	if helmDir == "" {
		helmDir = DefaultHelmDir
	}
	base := filepath.Join(root, helmDir)
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}
	var chartNames []string
	for _, e := range entries {
		if e.IsDir() {
			chartNames = append(chartNames, e.Name())
		}
	}
	sort.Strings(chartNames)

	exceptionsPath := cfg.ExceptionsPath
	if exceptionsPath == "" {
		exceptionsPath = DefaultExceptionsPath
	}
	listed, err := loadExceptions(filepath.Join(root, exceptionsPath))
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, name := range chartNames {
		known[name] = true
	}
	for _, name := range sortedKeys(listed) {
		if !known[name] {
			return nil, fmt.Errorf("%s lists chart %q, which is not under %s: delete the entry", exceptionsPath, name, helmDir)
		}
	}

	out := &Outcome{Pass: true, Gated: cfg.Gate}
	for _, name := range chartNames {
		dir := filepath.Join(base, name)
		cr := ChartResult{Name: name}

		bearing, err := podBearing(dir)
		if err != nil {
			return nil, err
		}
		if !bearing {
			cr.Status = "N/A"
			out.Charts = append(out.Charts, cr)
			continue
		}
		cr.PodBearing = true
		for _, f := range []struct {
			field *bool
			re    *regexp.Regexp
		}{
			{&cr.RunAsNonRoot, runAsNonRootRe},
			{&cr.ReadOnlyRootFS, readOnlyFSRe},
			{&cr.DropAll, dropAllRe},
			{&cr.NoPrivEsc, noPrivEscRe},
		} {
			if *f.field, err = dirMatches(dir, f.re); err != nil {
				return nil, err
			}
		}
		cr.Status = classify(cr)
		cr.Exception = listed[name]

		if cr.Status == "NON-CONFORMANT" && cr.Exception == "" {
			out.Violations = append(out.Violations, name)
		}
		out.Charts = append(out.Charts, cr)
	}
	for _, cr := range out.Charts {
		if cr.Exception != "" && cr.Status != "NON-CONFORMANT" {
			out.StaleExceptions = append(out.StaleExceptions, cr.Name)
		}
	}
	if len(out.Violations) > 0 || len(out.StaleExceptions) > 0 {
		out.Pass = false
	}
	return out, nil
}

func classify(cr ChartResult) string {
	yes := 0
	for _, v := range []bool{cr.RunAsNonRoot, cr.ReadOnlyRootFS, cr.DropAll, cr.NoPrivEsc} {
		if v {
			yes++
		}
	}
	switch yes {
	case 4:
		return "CONFORMANT"
	case 2, 3:
		return "PARTIAL"
	default:
		return "NON-CONFORMANT"
	}
}

// podBearing reports whether the chart deploys pod-bearing resources.
func podBearing(dir string) (bool, error) {
	matched, err := dirMatches(filepath.Join(dir, "templates"), podKindRe)
	if err != nil || matched {
		return matched, err
	}
	for _, f := range []struct {
		name string
		re   *regexp.Regexp
	}{{"Chart.yaml", chartDepsRe}, {"values.yaml", valuesPodFieldRe}} {
		data, err := os.ReadFile(filepath.Join(dir, f.name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("reading %s: %w", filepath.Join(dir, f.name), err)
		}
		if f.re.Match(data) {
			return true, nil
		}
	}
	return false, nil
}

// dirMatches reports whether any file under dir (recursive) matches re. A dir
// that does not exist matches nothing; any other walk or read error is returned,
// because a file the gate did not read may be the one that matches.
func dirMatches(dir string, re *regexp.Regexp) (bool, error) {
	matched := false
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if path == dir && os.IsNotExist(err) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		if re.Match(data) {
			matched = true
			return fs.SkipAll
		}
		return nil
	})
	return matched, err
}

// exceptionList is the shape of the exceptions file.
type exceptionList struct {
	Exceptions []struct {
		Chart  string `yaml:"chart"`
		Reason string `yaml:"reason"`
	} `yaml:"exceptions"`
}

// loadExceptions reads the exceptions file into chart -> reason. A missing file
// lists nothing; a malformed one, an unknown field, an entry without a chart or
// a reason, or a chart listed twice is an error.
func loadExceptions(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var list exceptionList
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&list); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	out := map[string]string{}
	for i, e := range list.Exceptions {
		chart, reason := strings.TrimSpace(e.Chart), strings.TrimSpace(e.Reason)
		if chart == "" || reason == "" {
			return nil, fmt.Errorf("%s: entry %d needs both chart and reason", path, i+1)
		}
		if _, dup := out[chart]; dup {
			return nil, fmt.Errorf("%s: chart %q is listed twice", path, chart)
		}
		out[chart] = reason
	}
	return out, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
