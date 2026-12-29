// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package alertsignals finds the alerts that cannot fire because nothing exports what they
// read. On 2026-12-15 that was 26 of 56 critical alerts (#552), and warnings too (#556): a scrape job that never existed, a
// metric renamed by a chart, a gauge declared and never set. promtool cannot see it, since a
// promtool case supplies the series itself.
package alertsignals

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"gopkg.in/yaml.v3"
)

// Lookback is how far back a series may have been seen. It spans the nightly rebuild of
// staging, whose metrics store is on another host, and a signal a change removed is still
// reported six hours later.
const Lookback = "6h"

// delivered are the severities Alertmanager sends to a person
// (infra/helm/monitoring/alertmanager.yml).
var delivered = []string{"critical", "page", "warning"}

// Rule is one recording or alerting rule.
type Rule struct {
	Alert  string            `yaml:"alert"`
	Record string            `yaml:"record"`
	Expr   string            `yaml:"expr"`
	Labels map[string]string `yaml:"labels"`
}

// Absent is a selector of a delivered alert that matches no series.
type Absent struct {
	Alert    string
	Selector string
}

func (a Absent) String() string { return a.Alert + ": " + a.Selector }

// Query runs an instant query and returns how many series it answers with.
type Query func(ctx context.Context, promql string) (int, error)

// Load reads every rule of the rule files in dir (infra/staging/metrics-store/render_rules.py
// writes them).
func Load(dir string) ([]Rule, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yml"))
	if err != nil {
		return nil, err
	}
	var rules []Rule
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var doc struct {
			Groups []struct {
				Rules []Rule `yaml:"rules"`
			} `yaml:"groups"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("decode %s: %w", f, err)
		}
		for _, g := range doc.Groups {
			rules = append(rules, g.Rules...)
		}
	}
	if len(rules) == 0 {
		return nil, fmt.Errorf("no rules in %s", dir)
	}
	return rules, nil
}

// Selectors returns, for each delivered alert, the selectors on exported series its
// expression depends on. A selector on a recorded series is replaced by those of the rules
// that record it and that its own matchers admit.
func Selectors(rules []Rule) (map[string][]string, error) {
	recorded := map[string][]Rule{}
	for _, r := range rules {
		if r.Record != "" {
			recorded[r.Record] = append(recorded[r.Record], r)
		}
	}
	out := map[string][]string{}
	for _, r := range rules {
		if r.Alert == "" || !slices.Contains(delivered, r.Labels["severity"]) {
			continue
		}
		found := map[string]bool{}
		if err := collect(r.Expr, recorded, found, map[string]bool{}); err != nil {
			return nil, fmt.Errorf("alert %s: %w", r.Alert, err)
		}
		for s := range found {
			out[r.Alert] = append(out[r.Alert], s)
		}
		sort.Strings(out[r.Alert])
	}
	return out, nil
}

func collect(expr string, recorded map[string][]Rule, found, seen map[string]bool) error {
	if seen[expr] {
		return nil
	}
	seen[expr] = true
	tree, err := metricsql.Parse(expr)
	if err != nil {
		return fmt.Errorf("parse %q: %w", expr, err)
	}
	var failed error
	metricsql.VisitAll(tree, func(node metricsql.Expr) {
		me, ok := node.(*metricsql.MetricExpr)
		if !ok || failed != nil {
			return
		}
		for _, filters := range me.LabelFilterss {
			sources := recorded[metricName(filters)]
			if len(sources) == 0 {
				one := metricsql.MetricExpr{LabelFilterss: [][]metricsql.LabelFilter{filters}}
				found[string(one.AppendString(nil))] = true
				continue
			}
			for _, src := range sources {
				if failed == nil && admits(filters, src.Labels) {
					failed = collect(src.Expr, recorded, found, seen)
				}
			}
		}
	})
	return failed
}

func metricName(filters []metricsql.LabelFilter) string {
	for _, f := range filters {
		if f.Label == "__name__" && !f.IsNegative && !f.IsRegexp {
			return f.Value
		}
	}
	return ""
}

// admits tells whether a recorded series with these static labels can match. A label the
// rule does not set may still come from its expression, so it does not exclude the rule.
func admits(filters []metricsql.LabelFilter, static map[string]string) bool {
	for _, f := range filters {
		v, ok := static[f.Label]
		if !ok {
			continue
		}
		matches := v == f.Value
		if f.IsRegexp {
			matches = regexp.MustCompile("^(?:" + f.Value + ")$").MatchString(v)
		}
		if matches == f.IsNegative {
			return false
		}
	}
	return true
}

// ShortWindows returns the rules that read a range shorter than floor, each with its range.
// rate and increase need two samples in the range: over a range of one scrape interval they
// see one, and answer nothing.
func ShortWindows(rules []Rule, floor time.Duration) ([]string, error) {
	var short []string
	for _, r := range rules {
		tree, err := metricsql.Parse(r.Expr)
		if err != nil {
			return nil, fmt.Errorf("parse %q: %w", r.Expr, err)
		}
		metricsql.VisitAll(tree, func(node metricsql.Expr) {
			roll, ok := node.(*metricsql.RollupExpr)
			if !ok || roll.Window == nil {
				return
			}
			if window := time.Duration(roll.Window.Duration(0)) * time.Millisecond; window < floor {
				short = append(short, fmt.Sprintf("%s%s [%s]", r.Alert, r.Record, window))
			}
		})
	}
	sort.Strings(short)
	return short, nil
}

// Unseen is why a selector may match nothing on a healthy platform.
type Unseen struct {
	Reason string
	// Evidence is a selector on a series the same exporter always has. It must match, so
	// an exporter that died is not mistaken for a condition that did not happen.
	Evidence string
	// Disabled is set when the selector is absent because the environment does not run the
	// component that exports it. Such an entry must go once the component runs, and Find
	// reports it then.
	Disabled Disabled
	// Scope is set when the selector's series are one per value of a label the environment
	// knows, such as each cell that has a registry writer. The selector is then judged once
	// per value, and each must match; with no value the environment has nothing the alert
	// covers, and nothing is required. Evidence and Disabled stay empty.
	Scope *Scope
}

// Scope is a label and the values the environment runs, each of which must have a series.
type Scope struct {
	Label  string
	Values []string
}

func (s *Scope) set() bool { return s != nil }

// scoped is selector with label equal to value, for each selector it holds.
func scoped(selector, label, value string) (string, error) {
	tree, err := metricsql.Parse(selector)
	if err != nil {
		return "", fmt.Errorf("parse %q: %w", selector, err)
	}
	me, ok := tree.(*metricsql.MetricExpr)
	if !ok || len(me.LabelFilterss) == 0 {
		return "", fmt.Errorf("%s is not a selector", selector)
	}
	for i := range me.LabelFilterss {
		if slices.ContainsFunc(me.LabelFilterss[i], func(f metricsql.LabelFilter) bool { return f.Label == label }) {
			return "", fmt.Errorf("%s already filters on %s", selector, label)
		}
		me.LabelFilterss[i] = append(me.LabelFilterss[i], metricsql.LabelFilter{Label: label, Value: value})
	}
	return string(me.AppendString(nil)), nil
}

// Disabled is a component the environment does not run yet.
type Disabled struct {
	// Issue tracks turning the component on, as "#123".
	Issue string
	// Running is a selector that matches as soon as the component runs. It is not always the
	// excused selector: a counter of the component's failures has no series while it is
	// healthy, so it would never tell that the component now runs.
	Running string
}

var issueRef = regexp.MustCompile(`^#[0-9]+$`)

// FirstEvent is the Unseen of a labelled counter whose exporter starts the series of a label
// value at the first event that carries it, as Traefik does for each response code. Its
// evidence is the counter's family, which the exporter has as soon as it counts anything.
// Only one selector on a counter (a name ending in _total) with a label matcher is taken: any
// other series is not born at an event, and excusing it would hide an exporter that lost it.
func FirstEvent(selector, reason string) (Unseen, error) {
	if strings.TrimSpace(reason) == "" {
		return Unseen{}, fmt.Errorf("%s: no reason", selector)
	}
	tree, err := metricsql.Parse(selector)
	if err != nil {
		return Unseen{}, fmt.Errorf("parse %q: %w", selector, err)
	}
	me, ok := tree.(*metricsql.MetricExpr)
	if !ok || len(me.LabelFilterss) != 1 {
		return Unseen{}, fmt.Errorf("%s is not one selector", selector)
	}
	filters := me.LabelFilterss[0]
	name := metricName(filters)
	if !strings.HasSuffix(name, "_total") {
		return Unseen{}, fmt.Errorf("%s does not name a counter", selector)
	}
	if !slices.ContainsFunc(filters, func(f metricsql.LabelFilter) bool { return f.Label != "__name__" }) {
		return Unseen{}, fmt.Errorf("%s reads no label, so nothing about it waits for an event of one kind", selector)
	}
	return Unseen{Reason: reason, Evidence: name}, nil
}

// Find returns the selectors of delivered alerts that matched no series within Lookback,
// the entries of unseen that no delivered alert reads any more, and the Disabled entries
// whose component runs now (its Running selector matched). A selector listed in unseen is
// judged by its evidence.
func Find(ctx context.Context, rules []Rule, query Query, unseen map[string]Unseen) (absent []Absent, stale, running []string, err error) {
	for s, u := range unseen {
		if u.Scope.set() {
			if u.Scope.Label == "" || u.Evidence != "" || u.Disabled != (Disabled{}) {
				return nil, nil, nil, fmt.Errorf("%s: a scoped entry names its label and has no evidence and no disabled component", s)
			}
			continue
		}
		if u.Disabled == (Disabled{}) {
			continue
		}
		if !issueRef.MatchString(u.Disabled.Issue) {
			return nil, nil, nil, fmt.Errorf("%s: disabled by %q, which is not an issue as #123", s, u.Disabled.Issue)
		}
		if strings.TrimSpace(u.Disabled.Running) == "" {
			return nil, nil, nil, fmt.Errorf("%s: disabled by %s with no selector that matches once the component runs", s, u.Disabled.Issue)
		}
	}
	byAlert, err := Selectors(rules)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(byAlert) == 0 {
		return nil, nil, nil, fmt.Errorf("no delivered alert among %d rules", len(rules))
	}
	count := map[string]int{}
	read := map[string]bool{}
	for alert, selectors := range byAlert {
		for _, s := range selectors {
			read[s] = true
			if u, ok := unseen[s]; ok && u.Scope.set() {
				for _, v := range u.Scope.Values {
					one, err := scoped(s, u.Scope.Label, v)
					if err != nil {
						return nil, nil, nil, fmt.Errorf("alert %s: %w", alert, err)
					}
					n, asked := count[one]
					if !asked {
						if n, err = query(ctx, "last_over_time("+one+"["+Lookback+"])"); err != nil {
							return nil, nil, nil, fmt.Errorf("alert %s, %s: %w", alert, one, err)
						}
						count[one] = n
					}
					if n == 0 {
						absent = append(absent, Absent{Alert: alert, Selector: one})
					}
				}
				continue
			}
			if u, ok := unseen[s]; ok {
				s = u.Evidence
			}
			n, asked := count[s]
			if !asked {
				if n, err = query(ctx, "last_over_time("+s+"["+Lookback+"])"); err != nil {
					return nil, nil, nil, fmt.Errorf("alert %s, %s: %w", alert, s, err)
				}
				count[s] = n
			}
			if n == 0 {
				absent = append(absent, Absent{Alert: alert, Selector: s})
			}
		}
	}
	for s, u := range unseen {
		if !read[s] {
			stale = append(stale, s)
			continue
		}
		if u.Disabled == (Disabled{}) || u.Scope.set() {
			continue
		}
		n, err := query(ctx, "last_over_time("+u.Disabled.Running+"["+Lookback+"])")
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s, disabled by %s: %w", s, u.Disabled.Issue, err)
		}
		if n > 0 {
			running = append(running, s)
		}
	}
	sort.Slice(absent, func(i, j int) bool {
		return absent[i].Alert+absent[i].Selector < absent[j].Alert+absent[j].Selector
	})
	sort.Strings(stale)
	sort.Strings(running)
	return absent, stale, running, nil
}

// PrometheusQuery asks the Prometheus at base.
func PrometheusQuery(client *http.Client, base string) Query {
	return func(ctx context.Context, promql string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/api/v1/query",
			strings.NewReader(url.Values{"query": {"count(" + promql + ")"}}.Encode()))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		var answer struct {
			Status string `json:"status"`
			Error  string `json:"error"`
			Data   struct {
				Result []struct {
					Value [2]any `json:"value"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
			return 0, fmt.Errorf("HTTP %d: %w", resp.StatusCode, err)
		}
		if answer.Status != "success" {
			return 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, answer.Error)
		}
		// count() of no series is an empty vector.
		return len(answer.Data.Result), nil
	}
}
