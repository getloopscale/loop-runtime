// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The metrics store is where the alerts are evaluated (#525): the Prometheus of every
// cluster is an agent and reads no rule. So every alert the repository defines has to be
// in the rule files render_rules.py writes, or it is evaluated nowhere. Before #525 the
// store loaded 11 of them.

// definedAlerts returns every alert of the PrometheusRule manifests and of the alert
// templates of the admission-policies chart, rendered with helm as the chart installs them.
func definedAlerts(t *testing.T) map[string]string {
	t.Helper()
	root := repoRoot(t)
	alerts := map[string]string{}
	collect := func(source string, raw []byte) {
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		for {
			var doc struct {
				Kind string `yaml:"kind"`
				Spec struct {
					Groups []storeRuleGroup `yaml:"groups"`
				} `yaml:"spec"`
			}
			if err := dec.Decode(&doc); err != nil {
				break
			}
			if doc.Kind != "PrometheusRule" {
				continue
			}
			for _, g := range doc.Spec.Groups {
				for _, r := range g.Rules {
					if r.Alert != "" {
						alerts[r.Alert] = source
					}
				}
			}
		}
	}
	manifests, err := filepath.Glob(filepath.Join(root, "infra", "helm", "monitoring", "manifests", "prometheusrule-*.yaml"))
	if err != nil || len(manifests) == 0 {
		t.Fatalf("no PrometheusRule manifests (%v)", err)
	}
	for _, m := range manifests {
		raw, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		collect(filepath.Base(m), raw)
	}
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatal("helm is not on PATH: the admission-policies alerts are a helm template")
	}
	chart := filepath.Join(root, "charts", "loop-runtime-admission-policies")
	out, err := exec.Command(helm, "template", "admission-policies", chart).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %s: %v\n%s", chart, err, out)
	}
	collect("loop-runtime-admission-policies", out)
	return alerts
}

func TestMetricsStoreEvaluatesEveryDefinedAlert(t *testing.T) {
	loaded := metricsStoreAlerts(t)
	defined := definedAlerts(t)
	var missing []string
	for name, source := range defined {
		if !loaded[name] {
			missing = append(missing, name+" ("+source+")")
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("the metrics store evaluates %d of %d alerts; missing:\n  %s",
			len(defined)-len(missing), len(defined), strings.Join(missing, "\n  "))
	}
}

type alertmanagerConfig struct {
	Global map[string]any `yaml:"global"`
	Route  struct {
		Receiver string `yaml:"receiver"`
		Routes   []struct {
			Matchers []string `yaml:"matchers"`
			Receiver string   `yaml:"receiver"`
		} `yaml:"routes"`
	} `yaml:"route"`
	Receivers []struct {
		Name         string `yaml:"name"`
		EmailConfigs []struct {
			To           string `yaml:"to"`
			SendResolved bool   `yaml:"send_resolved"`
		} `yaml:"email_configs"`
		WebhookConfigs []struct {
			URL          string `yaml:"url"`
			URLFile      string `yaml:"url_file"`
			SendResolved bool   `yaml:"send_resolved"`
		} `yaml:"webhook_configs"`
	} `yaml:"receivers"`
}

// receiverFor follows the first matching child route for an alert with only a severity
// label, the way Alertmanager does for routes without `continue`. A route that matches on
// alertname (Watchdog's) does not match such an alert.
func (c alertmanagerConfig) receiverFor(t *testing.T, severity string) string {
	t.Helper()
	for _, r := range c.Route.Routes {
		for _, m := range r.Matchers {
			if strings.HasPrefix(m, "alertname=") {
				continue
			}
			re := regexp.MustCompile(`^severity(=~|=)"(.*)"$`)
			parts := re.FindStringSubmatch(m)
			if parts == nil {
				t.Fatalf("route matcher %q is not a severity matcher this test understands", m)
			}
			if (parts[1] == "=" && parts[2] == severity) ||
				(parts[1] == "=~" && regexp.MustCompile("^(?:"+parts[2]+")$").MatchString(severity)) {
				return r.Receiver
			}
		}
	}
	return c.Route.Receiver
}

func loadAlertmanagerConfig(t *testing.T) alertmanagerConfig {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helm", "monitoring", "alertmanager.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var c alertmanagerConfig
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// A critical alert reaches the inbox and the phone, a warning the inbox, and each one
// says when it resolves (#525). The credentials are files, never values in the config.
func TestAlertmanagerDeliversCriticalByEmailAndPhoneAndWarningByEmail(t *testing.T) {
	c := loadAlertmanagerConfig(t)
	if got := c.Global["smtp_auth_password_file"]; got != "/etc/alertmanager/secrets/resend-api-key" {
		t.Errorf("smtp_auth_password_file = %v, want the Resend key file", got)
	}
	if _, inline := c.Global["smtp_auth_password"]; inline {
		t.Error("the SMTP password is inline in alertmanager.yml")
	}
	byName := map[string]int{}
	for i, r := range c.Receivers {
		byName[r.Name] = i
	}
	check := func(severity string, wantPhone bool) {
		name := c.receiverFor(t, severity)
		i, ok := byName[name]
		if !ok {
			t.Fatalf("severity %s routes to %q, which is not a receiver", severity, name)
		}
		r := c.Receivers[i]
		if len(r.EmailConfigs) != 1 || r.EmailConfigs[0].To != "admin@getloopscale.com" || !r.EmailConfigs[0].SendResolved {
			t.Errorf("severity %s: receiver %s does not email admin@getloopscale.com with send_resolved", severity, name)
		}
		phone := false
		for _, w := range r.WebhookConfigs {
			if w.URL != "" {
				t.Errorf("receiver %s has an inline webhook url; the ntfy topic is a secret", name)
			}
			if w.URLFile == "/etc/alertmanager/secrets/ntfy-url" && w.SendResolved {
				phone = true
			}
		}
		if phone != wantPhone {
			t.Errorf("severity %s: ntfy push = %v, want %v", severity, phone, wantPhone)
		}
	}
	check("critical", true)
	check("page", true)
	check("warning", false)
}

// The store sends its alerts to the Alertmanager compose.yaml runs beside it.
func TestStagingStoreSendsAlertsToItsAlertmanager(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "infra", "staging", "metrics-store")
	var prom map[string]any
	raw, err := os.ReadFile(filepath.Join(dir, "prometheus.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &prom); err != nil {
		t.Fatal(err)
	}
	target := dig(prom, "alerting", "alertmanagers", 0, "static_configs", 0, "targets", 0)
	var compose map[string]any
	raw, err = os.ReadFile(filepath.Join(dir, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	am := dig(compose, "services", "alertmanager")
	if am == nil {
		t.Fatal("compose.yaml runs no alertmanager")
	}
	image, _ := dig(am, "image").(string)
	if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Errorf("alertmanager image %q is not pinned by digest", image)
	}
	listen := ""
	for _, a := range dig(am, "command").([]any) {
		if s, _ := a.(string); strings.HasPrefix(s, "--web.listen-address=") {
			listen = strings.TrimPrefix(s, "--web.listen-address=")
		}
	}
	if listen == "" || target != listen {
		t.Errorf("prometheus.yml sends alerts to %v, the alertmanager listens on %q", target, listen)
	}
}
