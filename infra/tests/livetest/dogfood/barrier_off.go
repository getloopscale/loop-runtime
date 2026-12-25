// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"strings"

	"github.com/VictoriaMetrics/metricsql"
	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/infra/tests/livetest/alertsignals"
)

// No staging cell runs the write barrier: cellBarrier.enabled defaults to false and the cell
// helmfile does not set it (#1538). The metrics store loads its two alerts anyway.
const barrierIssue = "#1538"

// barrierRegistrationsFile holds the webhooks the barrier server registers, generated from
// barrierserver.Registrations (operators/cmd/cell-operator). The path is from this package's
// directory, where go test runs.
const barrierRegistrationsFile = "../../../../charts/loop-runtime-admission-policies/files/cell-barrier-registrations.yaml"

// What LoopRuntimeBarrierReplicasLow and LoopRuntimeBarrierUnreachable read
// (charts/loop-runtime-admission-policies/templates/cell-barrier-alerts.yaml).
const (
	barrierReplicasSelector    = `kube_deployment_status_replicas_available{namespace="loop-runtime-system",deployment="loop-runtime-barrier"}`
	barrierUnreachableSelector = `apiserver_admission_webhook_rejection_count{error_type="calling_webhook_error",name=~".*(barrier|exclusive)\\.runtime\\.getloopscale\\.com|scale-(bounds|chain)\\.runtime\\.getloopscale\\.com"}`
)

// withBarrierOff is unseen with the barrier's two alerts excused, as Disabled entries. The
// rejection counter of the Unreachable alert has no series while the barrier is healthy, so
// it cannot tell that the barrier runs: its entry is judged by the API server's requests to
// the webhooks the registrations file names. A registered webhook the alert's name matcher
// does not cover is refused, since the alert would stay silent while that webhook fails.
func withBarrierOff(unseen map[string]alertsignals.Unseen, registrationsFile string) (map[string]alertsignals.Unseen, error) {
	names, err := webhookNames(registrationsFile)
	if err != nil {
		return nil, err
	}
	matcher, err := nameMatcher(barrierUnreachableSelector)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if !matcher.MatchString(n) {
			return nil, fmt.Errorf("the barrier registers %s, which LoopRuntimeBarrierUnreachable's name matcher %s does not cover", n, matcher)
		}
	}
	quoted := make([]string, 0, len(names))
	for _, n := range names {
		quoted = append(quoted, regexp.QuoteMeta(n))
	}
	requests := `apiserver_admission_webhook_request_total{name=~"` +
		strings.ReplaceAll(strings.Join(quoted, "|"), `\`, `\\`) + `"}`

	out := maps.Clone(unseen)
	for selector, u := range map[string]alertsignals.Unseen{
		barrierReplicasSelector: {
			Reason:   "no staging cell runs the write barrier (" + barrierIssue + "), so it has no Deployment",
			Evidence: `kube_deployment_status_replicas_available{namespace="loop-runtime-system"}`,
			Disabled: alertsignals.Disabled{Issue: barrierIssue, Running: barrierReplicasSelector},
		},
		barrierUnreachableSelector: {
			Reason:   "no staging cell runs the write barrier (" + barrierIssue + "), so no API server calls its webhooks",
			Evidence: `apiserver_admission_webhook_rejection_count`,
			Disabled: alertsignals.Disabled{Issue: barrierIssue, Running: requests},
		},
	} {
		if _, ok := out[selector]; ok {
			return nil, fmt.Errorf("%s is excused twice", selector)
		}
		out[selector] = u
	}
	return out, nil
}

// webhookNames are the names of the webhooks of every configuration in file.
func webhookNames(file string) ([]string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var names []string
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc struct {
			Webhooks []struct {
				Name string `yaml:"name"`
			} `yaml:"webhooks"`
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode %s: %w", file, err)
		}
		for _, w := range doc.Webhooks {
			if w.Name == "" {
				return nil, fmt.Errorf("%s: a webhook without a name", file)
			}
			names = append(names, w.Name)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s registers no webhook", file)
	}
	return names, nil
}

// nameMatcher is the name=~ matcher of selector, anchored as Prometheus anchors it.
func nameMatcher(selector string) (*regexp.Regexp, error) {
	tree, err := metricsql.Parse(selector)
	if err != nil {
		return nil, fmt.Errorf("parse %q: %w", selector, err)
	}
	me, ok := tree.(*metricsql.MetricExpr)
	if !ok || len(me.LabelFilterss) != 1 {
		return nil, fmt.Errorf("%s is not one selector", selector)
	}
	for _, f := range me.LabelFilterss[0] {
		if f.Label == "name" && f.IsRegexp && !f.IsNegative {
			return regexp.Compile("^(?:" + f.Value + ")$")
		}
	}
	return nil, fmt.Errorf("%s has no name=~ matcher", selector)
}
