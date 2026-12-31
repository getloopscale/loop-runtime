// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/getloopscale/loop-runtime/infra/tests/internal/dockertest"
	"github.com/getloopscale/loop-runtime/infra/tests/testimages"
)

// OpenBao's audit trail (#553), run for real: the server of the version the chart installs,
// with the listener, telemetry and audit stanzas staging renders, the rotation script its
// sidecar runs, and the Promtail job that reads its log. The seal, the storage and TLS are
// the only parts of the config replaced, since a test has no KMS, cluster or certificate.

const (
	openBaoImage  = testimages.OpenBao
	promtailImage = testimages.Promtail
)

var stagingSecretsEnv = []string{"OPENBAO_AWS_KMS_KEY_ID=unused", "LOOP_RUNTIME_LOKI_ALB_DNS_NAME=loki.example"}


func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// withoutBlocks removes every HCL block whose header starts with one of the given words.
func withoutBlocks(config string, headers ...string) string {
	var kept []string
	depth := 0
	for _, line := range strings.Split(config, "\n") {
		trimmed := strings.TrimSpace(line)
		if depth == 0 {
			drop := false
			for _, h := range headers {
				drop = drop || strings.HasPrefix(trimmed, h+" ")
			}
			if !drop {
				kept = append(kept, line)
				continue
			}
		}
		depth += strings.Count(line, "{") - strings.Count(line, "}")
	}
	return strings.Join(kept, "\n")
}

type auditedServer struct {
	t           *testing.T
	name, token string
	// keys are the unseal keys, two of which are a quorum.
	keys []string
}

func (s auditedServer) exec(args ...string) (string, error) {
	out, err := exec.Command("docker", append([]string{"exec", "-e", "BAO_TOKEN=" + s.token, s.name}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (s auditedServer) must(args ...string) string {
	s.t.Helper()
	out, err := s.exec(args...)
	if err != nil {
		s.t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (s auditedServer) log() string { s.t.Helper(); return docker(s.t, "logs", s.name) }

// startAuditedServer runs OpenBao with staging's audit config, initialised and unsealed, and
// its audit file on a 1 MiB volume.
func startAuditedServer(t *testing.T) auditedServer {
	t.Helper()
	values := helmfileValues(t, "secrets.helmfile.yaml.gotmpl", "staging", "openbao", stagingSecretsEnv...)
	config, _ := dig(values, "server", "ha", "raft", "config").(string)
	config = withoutBlocks(config, "seal", "storage", "service_registration")
	config = strings.ReplaceAll(config, "tls_disable = 0", "tls_disable = 1")
	config = regexp.MustCompile(`(?m)^\s*tls_(cert|key)_file.*\n`).ReplaceAllString(config, "")
	config += "\nstorage \"file\" {\n  path = \"/tmp/data\"\n}\n"

	dir := t.TempDir()
	// The container's uid is not this process's.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "config.hcl")
	if err := os.WriteFile(file, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("openbao-audit-test-%d", time.Now().UnixNano())
	docker(t, "volume", "create", "--driver", "local", "--opt", "type=tmpfs", "--opt", "device=tmpfs",
		"--opt", "o=size=1m,uid=100,gid=1000", name)
	t.Cleanup(func() { _ = exec.Command("docker", "volume", "rm", "-f", name).Run() })
	docker(t, "run", "-d", "--name", name, "--user", "100:1000", "-e", "BAO_ADDR=http://127.0.0.1:8200",
		"-v", file+":/config.hcl:ro", "-v", name+":/openbao/audit", "--entrypoint", "bao", openBaoImage,
		"server", "-config=/config.hcl")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	server := auditedServer{t: t, name: name}
	var initOut string
	eventually(t, "OpenBao to initialise", func() bool {
		out, err := server.exec("bao", "operator", "init", "-key-shares=3", "-key-threshold=2", "-format=json")
		initOut = out
		return err == nil
	})
	var keys struct {
		Unseal []string `json:"unseal_keys_b64"`
		Root   string   `json:"root_token"`
	}
	if err := json.Unmarshal([]byte(initOut), &keys); err != nil || len(keys.Unseal) != 3 {
		t.Fatalf("decode the init output: %v", err)
	}
	server.token, server.keys = keys.Root, keys.Unseal
	for _, key := range keys.Unseal[:2] {
		server.must("bao", "operator", "unseal", key)
	}
	eventually(t, "OpenBao to become active", func() bool { _, err := server.exec("bao", "token", "lookup"); return err == nil })
	return server
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// auditEntries decodes the audit entries among the server's log lines.
func auditEntries(log string) []map[string]any {
	var entries []map[string]any
	for _, line := range strings.Split(log, "\n") {
		var e map[string]any
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &e) == nil && e["request"] != nil {
			entries = append(entries, e)
		}
	}
	return entries
}

func TestOpenBaoAuditTrail(t *testing.T) {
	dockertest.Require(t)
	server := startAuditedServer(t)
	const auditFile = "/openbao/audit/audit.log"
	const secretValue = "marker-3f9b1c7e5d"

	server.must("bao", "secrets", "enable", "-path=secret", "kv-v2")
	server.must("bao", "auth", "enable", "approle")
	server.must("bao", "kv", "put", "secret/marker", "value="+secretValue)
	server.must("bao", "kv", "get", "secret/marker")

	// Both devices hold the read, and neither holds the value.
	onVolume := server.must("cat", auditFile)
	for device, trail := range map[string]string{"stdout": server.log(), "file": onVolume} {
		found := false
		for _, e := range auditEntries(trail) {
			if e["type"] == "response" && dig(e, "request", "path") == "secret/data/marker" && dig(e, "request", "operation") == "read" {
				found = true
				if v, _ := dig(e, "response", "data", "data", "value").(string); !strings.HasPrefix(v, "hmac-sha256:") {
					t.Errorf("device %s logs the value as %q, want an HMAC", device, v)
				}
			}
		}
		if !found {
			t.Errorf("device %s has no entry for the read of secret/data/marker", device)
		}
		if strings.Contains(trail, secretValue) {
			t.Errorf("device %s holds the secret's value in clear", device)
		}
	}

	// A refused login and a denied read, for the counters below.
	if out, err := server.exec("bao", "write", "auth/approle/login", "role_id=x", "secret_id=y"); err == nil {
		t.Fatalf("a login with a made-up role succeeded: %s", out)
	}
	limited := auditedServer{t: t, name: server.name, token: server.must("bao", "token", "create", "-policy=default", "-field=token")}
	if out, err := limited.exec("bao", "read", "secret/data/marker"); err == nil {
		t.Fatalf("the default policy read the secret: %s", out)
	}

	// The metrics listener gives out metrics and nothing else.
	metrics := server.must("wget", "-qO-", "http://127.0.0.1:9102/v1/sys/metrics?format=prometheus")
	for _, series := range []string{"vault_audit_log_request_count", "vault_audit_file__log_request_count"} {
		if !strings.Contains(metrics, "\n"+series+" ") {
			t.Errorf("OpenBao exports no %s, which the audit device alerts read", series)
		}
	}
	if out, err := server.exec("wget", "-qO-", "http://127.0.0.1:9102/v1/sys/seal-status"); err == nil {
		t.Errorf("the metrics listener answers sys/seal-status: %s", out)
	}

	// With the audit volume full, OpenBao serves and records on stdout, and says which device failed.
	server.must("sh", "-c", "cat /dev/zero >/openbao/audit/fill 2>/dev/null || true")
	before := len(auditEntries(server.log()))
	if got := server.must("bao", "kv", "get", "-field=value", "secret/marker"); got != secretValue {
		t.Errorf("with the audit volume full OpenBao answered %q, want the secret", got)
	}
	full := server.log()
	if after := len(auditEntries(full)); after <= before {
		t.Errorf("stdout recorded nothing while the file device failed (%d entries before, %d after)", before, after)
	}
	if !strings.Contains(full, "backend failed to log request: backend=file/") {
		t.Error("OpenBao did not log the failing file device, the line VaultAuditDeviceWriteFailing counts")
	}

	// With space again it writes to the file again, and the sidecar's script rotates it.
	server.must("rm", "/openbao/audit/fill")
	lines := func(file string) string { return server.must("sh", "-c", "grep -c . "+file+" || true") }
	stalled := lines(auditFile)
	server.must("bao", "token", "lookup")
	if resumed := lines(auditFile); resumed == stalled {
		t.Errorf("the audit file still has %s entries after the volume was freed", resumed)
	}
	rotateScript := filepath.Join(repoRoot(t), "infra", "helmfile", "values", "openbao-audit-rotate.sh")
	docker(t, "run", "-d", "--rm", "--name", server.name+"-rotate", "--user", "100:1000", "--pid", "container:"+server.name,
		"--read-only", "--cap-drop", "ALL", "-v", server.name+":/openbao/audit", "-v", rotateScript+":/rotate.sh:ro",
		"-e", "AUDIT_FILE="+auditFile, "-e", "AUDIT_MAX_BYTES=1", "-e", "AUDIT_FILES_KEPT=2", "-e", "AUDIT_ROTATE_INTERVAL_SECONDS=1",
		"--entrypoint", "/bin/sh", openBaoImage, "/rotate.sh")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", server.name+"-rotate").Run() })
	for range 4 {
		server.must("bao", "token", "lookup")
		time.Sleep(1500 * time.Millisecond)
	}
	if names := server.must("sh", "-c", "ls /openbao/audit"); !strings.Contains(names, "audit.log.1") ||
		!strings.Contains(names, "audit.log.2") || strings.Contains(names, "audit.log.3") {
		t.Errorf("after several rotations that keep 2 files the volume holds:\n%s", names)
	}
	docker(t, "rm", "-f", server.name+"-rotate")
	server.must("bao", "token", "lookup")
	if lines(auditFile) == "0" {
		t.Error("after a rotation OpenBao does not write to the new audit file")
	}

	checkPromtailReadsTheTrail(t, server.log(), secretValue)
}

// checkPromtailReadsTheTrail runs staging's vault-audit job over a server log and checks the
// counters the alerts and the dashboard read, and the labels of what it would ship.
func checkPromtailReadsTheTrail(t *testing.T, serverLog, secretValue string) {
	t.Helper()
	values := helmfileValues(t, "secrets.helmfile.yaml.gotmpl", "staging", "promtail", stagingSecretsEnv...)
	job := scrapeJob(t, values, "vault-audit")
	// The chart passes the snippet through tpl, which turns {{"x"}} into x.
	raw, err := yaml.Marshal(job["pipeline_stages"])
	if err != nil {
		t.Fatal(err)
	}
	var stages any
	if err := yaml.Unmarshal([]byte(strings.NewReplacer(`{{"`, "", `"}}`, "").Replace(string(raw))), &stages); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var pod strings.Builder
	// The line of a device that could not be opened at start, as 2.5.4 prints it.
	serverLog += "\n" + `2026-12-15T03:31:05.779Z [ERROR] core: sanity check failed; unable to open "/openbao/audit/audit.log" for writing: permission denied`
	for _, line := range strings.Split(serverLog, "\n") {
		pod.WriteString(time.Now().UTC().Format(time.RFC3339Nano) + " stdout F " + line + "\n")
	}
	config, err := yaml.Marshal(map[string]any{
		"server":    map[string]any{"http_listen_port": 3101, "grpc_listen_port": 0},
		// The read position, which the test waits on, is published at every sync: 10 s by default.
		"positions": map[string]any{"filename": "/tmp/positions.yaml", "sync_period": "500ms"},
		"clients":   []any{map[string]any{"url": "http://127.0.0.1:9/loki/api/v1/push"}},
		"scrape_configs": []any{map[string]any{
			"job_name":        "vault-audit",
			"pipeline_stages": stages,
			"static_configs": []any{map[string]any{"targets": []any{"localhost"}, "labels": map[string]any{
				"loop_runtime_component": "vault-audit", "__path__": "/work/pod.log",
			}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"pod.log": pod.String(), "promtail.yaml": string(config)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	name := fmt.Sprintf("promtail-audit-test-%d", time.Now().UnixNano())
	docker(t, "run", "-d", "--name", name, "-p", "127.0.0.1::3101", "-v", dir+":/work:ro", promtailImage,
		"-config.file=/work/promtail.yaml", "-dry-run")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	address := docker(t, "port", name, "3101/tcp")

	metrics, err := awaitPromtailRead(promtailProbe{
		metrics: func() (string, error) {
			resp, err := http.Get("http://" + address + "/metrics")
			if err != nil {
				return "", err
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			return string(body), err
		},
		running: func() (bool, error) {
			out, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", name).CombinedOutput()
			if err != nil {
				return false, fmt.Errorf("%w: %s", err, out)
			}
			return strings.TrimSpace(string(out)) == "true", nil
		},
		logs: func() string { out, _ := exec.Command("docker", "logs", "--tail", "50", name).CombinedOutput(); return string(out) },
	}, "/work/pod.log", func(m string) bool { return strings.Contains(m, "vault_audit_device_write_failures_total") },
		60*time.Second, 5*time.Second, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	var audit []string
	for _, line := range strings.Split(metrics, "\n") {
		if strings.HasPrefix(line, "vault_audit_") {
			audit = append(audit, line)
		}
	}
	series := strings.Join(audit, "\n")
	for what, want := range map[string]string{
		"a refused login (VaultAuthFailureRateHigh)": `vault_audit_log_request_count\{[^}]*path="auth/approle/"[^}]*type="failure"[^}]*\} 1\b`,
		"a served read": `vault_audit_log_request_count\{[^}]*path="secret/"[^}]*type="success"[^}]*\} [1-9]`,
		"a denied read (VaultPolicyDenialRateHigh)":       `vault_audit_log_response_count\{[^}]*request_path="secret/"[^}]*response_type="permission denied"[^}]*\} 1\b`,
		"the last entry's time (VaultAuditLogStalled)":    `vault_audit_log_entry_timestamp_seconds\{[^}]*\} 1\.\d+e\+09`,
		"a failing device (VaultAuditDeviceWriteFailing)": `vault_audit_device_write_failures_total\{[^}]*\} [3-9]`,
	} {
		if !regexp.MustCompile(want).MatchString(series) {
			t.Errorf("Promtail has no series for %s (%s); it has:\n%s", what, want, series)
		}
	}

	shipped := docker(t, "logs", name)
	if !strings.Contains(shipped, "secret/data/marker") {
		t.Error("Promtail ships no entry for the read of secret/data/marker")
	}
	if strings.Contains(shipped, secretValue) {
		t.Error("Promtail ships the secret's value in clear")
	}
	// Every label of a shipped line makes a Loki stream.
	for _, labels := range regexp.MustCompile(`\{[^{}]*loop_runtime_component="vault-audit"[^{}]*\}`).FindAllString(shipped, -1) {
		if regexp.MustCompile(`\b(type|path|request_path|response_type|failure|login_failure)=`).MatchString(labels) {
			t.Errorf("a line is shipped with the labels of the counters: %s", labels)
			break
		}
	}
}

// scrapeJob returns a job of a Promtail release's scrapeConfigs snippet.
func scrapeJob(t *testing.T, values map[string]any, name string) map[string]any {
	t.Helper()
	snippet, _ := dig(values, "config", "snippets", "scrapeConfigs").(string)
	var jobs []map[string]any
	if err := yaml.Unmarshal([]byte(snippet), &jobs); err != nil {
		t.Fatalf("decode the scrapeConfigs snippet: %v", err)
	}
	for _, j := range jobs {
		if j["job_name"] == name {
			return j
		}
	}
	t.Fatalf("no scrape job named %s", name)
	return nil
}

func TestStagingSecretsClusterShipsItsLogsAndMetrics(t *testing.T) {
	bao := helmfileValues(t, "secrets.helmfile.yaml.gotmpl", "staging", "openbao", stagingSecretsEnv...)
	if dig(bao, "server", "auditStorage", "enabled") != true {
		t.Error("the audit file has no volume of its own")
	}
	if dig(bao, "server", "shareProcessNamespace") != true {
		t.Error("the rotation sidecar cannot signal the server without a shared process namespace")
	}
	if dig(bao, "server", "configAnnotation") != true {
		t.Error("a config change gives the StatefulSet no new revision, so openbao.sh would not restart the server")
	}

	promtail := helmfileValues(t, "secrets.helmfile.yaml.gotmpl", "staging", "promtail", stagingSecretsEnv...)
	if got := dig(promtail, "config", "clients", 0, "external_labels", "cluster"); got != "secrets" {
		t.Errorf("the logs are labelled cluster=%v, want secrets", got)
	}
	if dig(promtail, "podSecurityContext", "runAsNonRoot") != true {
		t.Error("Promtail on the secrets cluster may run as root")
	}
	if dig(promtail, "podAnnotations", "prometheus.io/scrape") != "true" {
		t.Error("nothing scrapes Promtail, whose counters the audit alerts read")
	}

	agent := helmfileValues(t, "secrets.helmfile.yaml.gotmpl", "staging", "prometheus-agent", stagingSecretsEnv...)
	if got := dig(agent, "server", "remoteWrite", 0, "url"); got != "http://10.77.0.1:9090/api/v1/write" {
		t.Errorf("the agent writes to %v, want staging's metrics store", got)
	}
	if got := dig(agent, "server", "global", "external_labels", "cluster"); got != "secrets" {
		t.Errorf("the metrics are labelled cluster=%v, want secrets", got)
	}
}

// TestVaultAuditDeviceAlerts runs the cases of testdata/vault_audit_device_alerts.yaml against
// the rules the metrics store loads.
func TestVaultAuditDeviceAlerts(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("promtool is not on PATH, and CI must test the alerts")
		}
		t.Skip("promtool is not on PATH (https://github.com/getloopscale/loop-runtime/issues/553)")
	}
	dir := t.TempDir()
	script := filepath.Join(repoRoot(t), "infra", "staging", "metrics-store", "render_rules.py")
	if out, err := exec.Command("python3", "-I", script, filepath.Join(dir, "rules")).CombinedOutput(); err != nil {
		t.Fatalf("render_rules.py: %v\n%s", err, out)
	}
	cases, err := os.ReadFile("testdata/vault_audit_device_alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "cases.yaml")
	if err := os.WriteFile(file, cases, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(promtool, "test", "rules", file).CombinedOutput(); err != nil {
		t.Errorf("promtool test rules: %v\n%s", err, out)
	}
}
