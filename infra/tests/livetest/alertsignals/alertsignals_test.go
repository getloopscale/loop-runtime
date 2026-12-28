// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package alertsignals

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func critical(name, expr string) Rule {
	return Rule{Alert: name, Expr: expr, Labels: map[string]string{"severity": "critical"}}
}

func TestSelectorsFollowRecordedSeriesToWhatIsExported(t *testing.T) {
	rules := []Rule{
		{Record: "sli:errors", Expr: `rate(api_errors_total[5m])`, Labels: map[string]string{"slo": "api"}},
		{Record: "sli:errors", Expr: `rate(build_errors_total[5m])`, Labels: map[string]string{"slo": "build"}},
		critical("APIBurn", `max(sli:errors{slo="api"}) > 0.1`),
		critical("TempoDown", `up{job="tempo"} == 0 or absent(up{job="tempo"} offset 5m)`),
		{Alert: "Minor", Expr: `queue_depth > 5`, Labels: map[string]string{"severity": "warning"}},
		{Alert: "Note", Expr: `ignored > 0`, Labels: map[string]string{"severity": "info"}},
	}
	got, err := Selectors(rules)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"APIBurn":   {`api_errors_total`},
		"Minor":     {`queue_depth`},
		"TempoDown": {`up{job="tempo"}`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("selectors = %v, want %v", got, want)
	}
}

func TestFindReportsALabelValueNothingExports(t *testing.T) {
	rules := []Rule{
		critical("JobRenamed", `up{job="gone"} == 0`),
		critical("Healthy", `up{job="api"} == 0`),
		critical("NotYetFailed", `builds_total{status="failed"} > 0`),
		critical("ExporterDied", `volume_bytes < 1`),
	}
	query := func(_ context.Context, q string) (int, error) {
		if strings.Contains(q, `job="api"`) || strings.Contains(q, "succeeded") {
			return 1, nil
		}
		return 0, nil
	}
	absent, stale, _, err := Find(context.Background(), rules, query,
		map[string]Unseen{
			`builds_total{status="failed"}`: {Reason: "no build failed", Evidence: `builds_total{status="succeeded"}`},
			`volume_bytes`:                  {Reason: "this volume type reports none", Evidence: `kubelet_pods`},
			`removed_metric`:                {Reason: "no alert reads it now", Evidence: `up`},
		})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Absent{
		{Alert: "ExporterDied", Selector: `kubelet_pods`},
		{Alert: "JobRenamed", Selector: `up{job="gone"}`},
	}; !reflect.DeepEqual(absent, want) {
		t.Errorf("absent = %v, want %v", absent, want)
	}
	if want := []string{"removed_metric"}; !reflect.DeepEqual(stale, want) {
		t.Errorf("stale = %v, want %v", stale, want)
	}
}

func TestFindFailsInsteadOfPassingWhenItCannotLook(t *testing.T) {
	down := func(context.Context, string) (int, error) { return 0, errors.New("connection refused") }
	if _, _, _, err := Find(context.Background(), []Rule{critical("A", "up == 0")}, down, nil); err == nil {
		t.Error("an unreachable store reads as no missing signal")
	}
	if _, _, _, err := Find(context.Background(), []Rule{{Record: "a", Expr: "b"}}, down, nil); err == nil {
		t.Error("a rule set with no alert reads as no missing signal")
	}
}

func TestPrometheusQueryTellsNoSeriesFromAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch q := r.FormValue("query"); q {
		case "count(present)":
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"metric":{},"value":[1,"3"]}]}}`))
		case "count(missing)":
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":"error","error":"parse error"}`))
		}
	}))
	defer srv.Close()
	query := PrometheusQuery(srv.Client(), srv.URL+"/")
	if n, err := query(context.Background(), "present"); err != nil || n == 0 {
		t.Errorf("present = %d, %v", n, err)
	}
	if n, err := query(context.Background(), "missing"); err != nil || n != 0 {
		t.Errorf("missing = %d, %v", n, err)
	}
	if _, err := query(context.Background(), "((("); err == nil {
		t.Error("an error answer reads as no series")
	}
}

func TestShortWindowsNamesTheRuleAndItsRange(t *testing.T) {
	got, err := ShortWindows([]Rule{
		critical("OneSample", `sum(rate(requests_total[1m])) > 0`),
		critical("Enough", `sum(rate(requests_total[4m])) > 0 and absent_over_time(up[1h])`),
		{Record: "job:errors", Expr: `increase(errors_total[90s])`},
		critical("NoRange", `up == 0`),
	}, 4*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"OneSample [1m0s]", "job:errors [1m30s]"}; !reflect.DeepEqual(got, want) {
		t.Errorf("short = %v, want %v", got, want)
	}
}

func TestFirstEventTakesOnlyALabelledCounter(t *testing.T) {
	got, err := FirstEvent(`traefik_service_requests_total{code=~"5.."}`, "born at the first 5xx")
	if err != nil {
		t.Fatal(err)
	}
	if want := (Unseen{Reason: "born at the first 5xx", Evidence: `traefik_service_requests_total`}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for selector, why := range map[string]string{
		`traefik_service_requests_total`:                       "reads no label, so its series exists from the first event of any kind",
		`kube_pod_info{namespace="x"}`:                         "a gauge, not a counter",
		`{__name__=~"x_total",code="500"}`:                     "names no metric",
		`x_total{code="500"} or y_total{code="500"}`:           "not one selector",
		`x_total{code="500" or code="502"}`:                    "more than one set of matchers",
		`x_total{code="500"`:                                   "does not parse",
		`rate(traefik_service_requests_total{code="500"}[5m])`: "not a selector",
	} {
		if _, err := FirstEvent(selector, "reason"); err == nil {
			t.Errorf("%s was accepted, but it is %s", selector, why)
		}
	}
	if _, err := FirstEvent(`x_total{code="500"}`, " "); err == nil {
		t.Error("an entry without a reason was accepted")
	}
}

func TestFindReportsADisabledComponentThatRunsNow(t *testing.T) {
	rules := []Rule{
		critical("BarrierLow", `replicas{deployment="barrier"} < 2`),
		critical("BarrierDown", `rejections_total{error_type="calling"} > 0`),
	}
	series := map[string]int{
		`replicas`: 1, `rejections_total`: 1,
		// The barrier runs on this cell now, and its webhooks are called.
		`requests_total{name="barrier"}`: 1,
	}
	query := func(_ context.Context, q string) (int, error) {
		return series[strings.TrimSuffix(strings.TrimPrefix(q, "last_over_time("), "["+Lookback+"])")], nil
	}
	absent, stale, running, err := Find(context.Background(), rules, query, map[string]Unseen{
		`replicas{deployment="barrier"}`: {Reason: "off", Evidence: `replicas`,
			Disabled: Disabled{Issue: "#7", Running: `replicas{deployment="barrier"}`}},
		`rejections_total{error_type="calling"}`: {Reason: "off", Evidence: `rejections_total`,
			Disabled: Disabled{Issue: "#7", Running: `requests_total{name="barrier"}`}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(absent) != 0 || len(stale) != 0 {
		t.Errorf("absent = %v, stale = %v, want none", absent, stale)
	}
	if want := []string{`rejections_total{error_type="calling"}`}; !reflect.DeepEqual(running, want) {
		t.Errorf("running = %v, want %v", running, want)
	}
}

func TestFindRefusesADisabledEntryWithoutItsIssueOrItsRunningSeries(t *testing.T) {
	rules := []Rule{critical("Low", `replicas{deployment="barrier"} < 2`)}
	query := func(context.Context, string) (int, error) { return 1, nil }
	for name, d := range map[string]Disabled{
		"no issue":          {Running: `replicas{deployment="barrier"}`},
		"an issue's title":  {Issue: "barrier off", Running: `replicas{deployment="barrier"}`},
		"no running series": {Issue: "#7"},
	} {
		_, _, _, err := Find(context.Background(), rules, query, map[string]Unseen{
			`replicas{deployment="barrier"}`: {Reason: "off", Evidence: `replicas`, Disabled: d},
		})
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A selector scoped to the cells that have a registry writer is judged once per cell: a cell
// without the series is reported, and an environment with no such cell requires nothing.
func TestFindJudgesAScopedSelectorOncePerValue(t *testing.T) {
	rules := []Rule{
		critical("TokenExpiring", `min by (cell) (writer_token_expiry_seconds) - time() < 3600`),
		critical("RenewalFailing", `sum by (cell) (increase(writer_renewal_failures_total[30m])) > 0`),
	}
	exported := map[string]bool{
		`writer_token_expiry_seconds{cell="cell-1"}`:   true,
		`writer_token_expiry_seconds{cell="cell-2"}`:   true,
		`writer_renewal_failures_total{cell="cell-1"}`: true,
	}
	var asked []string
	query := func(_ context.Context, q string) (int, error) {
		asked = append(asked, q)
		for s := range exported {
			if strings.Contains(q, s) {
				return 1, nil
			}
		}
		return 0, nil
	}
	in := func(cells ...string) map[string]Unseen {
		scope := &Scope{Label: "cell", Values: cells}
		return map[string]Unseen{
			`writer_token_expiry_seconds`:   {Reason: "one series per writer cell", Scope: scope},
			`writer_renewal_failures_total`: {Reason: "one series per writer cell", Scope: scope},
		}
	}
	absent, stale, running, err := Find(context.Background(), rules, query, in("cell-1", "cell-2"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Absent{{Alert: "RenewalFailing", Selector: `writer_renewal_failures_total{cell="cell-2"}`}}; !reflect.DeepEqual(absent, want) {
		t.Errorf("absent = %v, want %v", absent, want)
	}
	if len(stale) != 0 || len(running) != 0 {
		t.Errorf("stale %v, running %v, want none", stale, running)
	}
	asked = nil
	absent, _, _, err = Find(context.Background(), rules, query, in())
	if err != nil {
		t.Fatal(err)
	}
	if len(absent) != 0 || len(asked) != 0 {
		t.Errorf("with no writer cell: absent %v after asking %v, want nothing required and nothing asked", absent, asked)
	}
}

func TestFindRefusesAScopedEntryWithEvidenceOrWithoutItsLabel(t *testing.T) {
	rules := []Rule{critical("TokenExpiring", `writer_token_expiry_seconds < 3600`)}
	query := func(context.Context, string) (int, error) { return 1, nil }
	for name, u := range map[string]Unseen{
		"no label":      {Reason: "r", Scope: &Scope{Values: []string{"cell-1"}}},
		"with evidence": {Reason: "r", Evidence: "up", Scope: &Scope{Label: "cell", Values: []string{"cell-1"}}},
	} {
		if _, _, _, err := Find(context.Background(), rules, query, map[string]Unseen{`writer_token_expiry_seconds`: u}); err == nil {
			t.Errorf("%s: the entry was taken", name)
		}
	}
}
