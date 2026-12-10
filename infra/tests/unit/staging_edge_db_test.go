// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"gopkg.in/yaml.v3"

	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The public entry of customer databases (getloopscale/loop-runtime#271): HAProxy on the host
// takes the public 5432 and sends each connection to the database proxy (loop-databases#5) with
// a PROXY v2 header that carries the client's address. The Let's Encrypt certificate for
// db.staging.getloopscale.app is issued on the host and written as a Secret.

func TestTheDatabaseCertificateIsWrittenAsTheTenantPoolersTLSSecret(t *testing.T) {
	bin, log, lego := t.TempDir(), filepath.Join(t.TempDir(), "calls"), t.TempDir()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("hostinger-test-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin(t, bin, "lego", log, `mkdir -p "$EDGE_LEGO_DIR/certificates"
echo cert > "$EDGE_LEGO_DIR/certificates/db.example.test.crt"
echo key > "$EDGE_LEGO_DIR/certificates/db.example.test.key"
[ "$HOSTINGER_API_TOKEN" = hostinger-test-token ] || { echo "lego got no token" >&2; exit 1; }`)
	fakeBin(t, bin, "kubectl", log, `[ "$5" = get ] && { echo 4242; exit 0; }; cat >/dev/null`)

	out, err := runEdgeScript(t, "db-certificate.sh", bin,
		"EDGE_DB_HOST=db.example.test", "EDGE_LEGO_DIR="+lego, "EDGE_DNS_TOKEN_FILE="+token,
		"EDGE_CERT_EMAIL=ops@example.test", "DB_CERT_CONTEXT=core",
		"DB_CERT_NAMESPACE=loop-runtime-tenant-databases", "DB_CERT_SECRET=tenant-postgres-public-tls",
		"DB_CERT_POOLER=tenant-postgres-1-pooler")
	if err != nil {
		t.Fatalf("db-certificate.sh: %v\n%s", err, out)
	}
	calls := readFile(t, log)
	for _, want := range []string{
		"lego run --dns hostinger --domains db.example.test --domains *.db.example.test",
		"kubectl --context core -n loop-runtime-tenant-databases create secret tls tenant-postgres-public-tls --cert=" + lego + "/certificates/db.example.test.crt",
		"kubectl --context core apply -f -",
		// CloudNativePG does not notice a change to the Secret by itself (measured 2026-12-03:
		// PgBouncer kept the old certificate); an annotation on the Pooler makes it reconcile,
		// and PgBouncer reloads without a restart.
		"kubectl --context core -n loop-runtime-tenant-databases annotate pooler tenant-postgres-1-pooler loopscale.dev/client-tls-version=",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("no call %q in:\n%s", want, calls)
		}
	}
	if strings.Contains(calls+out, "hostinger-test-token") {
		t.Error("the Hostinger token reached a command line or the output")
	}
}

func TestTheDatabaseEntrySendsEachClientToTheProxyWithItsAddress(t *testing.T) {
	bin, log, units, conf := t.TempDir(), filepath.Join(t.TempDir(), "calls"), t.TempDir(), t.TempDir()
	fakeBin(t, bin, "kubectl", log, `echo 10.40.144.4; echo 10.40.128.13`)
	fakeBin(t, bin, "systemctl", log, ``)
	fakeBin(t, bin, "nft", log, ``)
	fakeBin(t, bin, "haproxy", log, ``)

	out, err := runEdgeScript(t, "db-entry.sh", bin, "DB_ENTRY_ADDRESS=203.0.113.7", "DB_ENTRY_CONTEXT=core",
		"DB_ENTRY_NODE_PORT=30545", "DB_ENTRY_HEALTH_NODE_PORT=30546", "DB_ENTRY_UNIT_DIR="+units, "DB_ENTRY_CONFIG_DIR="+conf)
	if err != nil {
		t.Fatalf("db-entry.sh: %v\n%s", err, out)
	}
	cfg := readFile(t, filepath.Join(conf, "haproxy.cfg"))
	for _, want := range []string{
		// The public address alone: the AWS emulator holds 5432 on the emulator network.
		"bind 203.0.113.7:5432",
		"mode tcp",
		// Every worker, each checked on the proxy's readiness, and every connection opened
		// with a PROXY v2 header that carries the client's address.
		"server node-1 10.40.144.4:30545 check port 30546 send-proxy-v2",
		"server node-2 10.40.128.13:30545 check port 30546 send-proxy-v2",
		"option httpchk GET /readyz",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("haproxy.cfg lacks %q:\n%s", want, cfg)
		}
	}
	calls := readFile(t, log)
	for _, want := range []string{
		"!node-role.kubernetes.io/control-plane",
		"nft -D db_entry_address=203.0.113.7 -f " + filepath.Join(repoRoot(), "infra/staging/edge/db-entry.nft"),
		"haproxy -c -q -f " + filepath.Join(conf, "haproxy.cfg"),
		// The forwarder it replaces hid every client behind the host's address.
		"systemctl disable --now loop-runtime-db-entry.socket",
		"systemctl reload-or-restart loop-runtime-db-entry.service",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("no call %q in:\n%s", want, calls)
		}
	}
	if strings.Index(calls, "haproxy -c") > strings.Index(calls, "reload-or-restart") {
		t.Errorf("the configuration is applied before it is checked:\n%s", calls)
	}
	unit := readFile(t, filepath.Join(units, "loop-runtime-db-entry.service"))
	if !strings.Contains(unit, "ExecStart=/usr/sbin/haproxy -Ws -f "+filepath.Join(conf, "haproxy.cfg")) {
		t.Errorf("the unit does not run HAProxy on the written configuration:\n%s", unit)
	}
}

func TestTheDatabaseEntryKeepsTheRunningConfigurationWhenTheNewOneIsInvalid(t *testing.T) {
	bin, log, conf := t.TempDir(), filepath.Join(t.TempDir(), "calls"), t.TempDir()
	fakeBin(t, bin, "kubectl", log, `echo 10.40.144.4`)
	fakeBin(t, bin, "systemctl", log, ``)
	fakeBin(t, bin, "nft", log, ``)
	fakeBin(t, bin, "haproxy", log, `[ "$1" = -c ] && { echo "[ALERT] parsing error" >&2; exit 1; }`)
	out, err := runEdgeScript(t, "db-entry.sh", bin, "DB_ENTRY_ADDRESS=203.0.113.7", "DB_ENTRY_CONTEXT=core",
		"DB_ENTRY_NODE_PORT=30545", "DB_ENTRY_HEALTH_NODE_PORT=30546", "DB_ENTRY_UNIT_DIR="+t.TempDir(), "DB_ENTRY_CONFIG_DIR="+conf)
	if err == nil {
		t.Fatalf("db-entry.sh accepted a configuration HAProxy refused:\n%s", out)
	}
	if strings.Contains(readFile(t, log), "reload-or-restart") {
		t.Error("an invalid configuration was applied")
	}
}

// The per-source limits stay on the host, ahead of ufw's chains: they drop a flood before
// it costs the proxy a TLS handshake.
func TestTheDatabaseEntryLimitsEachSourceAddress(t *testing.T) {
	rules := readRepoFile(t, "infra", "staging", "edge", "db-entry.nft")
	for _, want := range []string{
		"table inet loop_runtime_db_entry",
		"delete table inet loop_runtime_db_entry",
		"hook input priority filter - 10",
		"ip daddr $db_entry_address tcp dport 5432 ct state new add @db_entry_conns { ip saddr ct count over 32 }",
		"ip daddr $db_entry_address tcp dport 5432 ct state new update @db_entry_rate { ip saddr limit rate over 10/second burst 20 packets }",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("db-entry.nft lacks %q", want)
		}
	}
}

// The emulated RDS of staging listens on 5432 too, on the emulator network, and every pod of
// a cluster node reaches it from the node's one address. A rule on the port alone counted
// all of a node's platform connections against one customer's budget, and Hydra's database
// dials were reset (#425). Every rule on 5432 names the public address.
func TestTheDatabaseEntryLimitsOnlyThePublicAddress(t *testing.T) {
	rules := readRepoFile(t, "infra", "staging", "edge", "db-entry.nft")
	matched := 0
	for _, line := range strings.Split(rules, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "dport 5432") {
			continue
		}
		matched++
		if !strings.HasPrefix(line, "ip daddr $db_entry_address ") {
			t.Errorf("a rule on 5432 matches any destination, the emulated RDS included: %s", line)
		}
	}
	if matched == 0 {
		t.Fatal("db-entry.nft has no rule on 5432")
	}

	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	fakeBin(t, bin, "kubectl", log, `echo 10.40.144.4`)
	fakeBin(t, bin, "systemctl", log, ``)
	fakeBin(t, bin, "nft", log, ``)
	fakeBin(t, bin, "haproxy", log, ``)
	out, err := runEdgeScript(t, "db-entry.sh", bin, "DB_ENTRY_ADDRESS=203.0.113.7", "DB_ENTRY_CONTEXT=core",
		"DB_ENTRY_NODE_PORT=30545", "DB_ENTRY_HEALTH_NODE_PORT=30546", "DB_ENTRY_UNIT_DIR="+t.TempDir(), "DB_ENTRY_CONFIG_DIR="+t.TempDir())
	if err != nil {
		t.Fatalf("db-entry.sh: %v\n%s", err, out)
	}
	want := "nft -D db_entry_address=203.0.113.7 -f " + filepath.Join(repoRoot(), "infra/staging/edge/db-entry.nft")
	if calls := readFile(t, log); !strings.Contains(calls, want) {
		t.Errorf("db-entry.sh does not load the limits for the public address; want %q in:\n%s", want, calls)
	}
}

func TestTheDatabaseEntryRefusesAClusterWithoutWorkers(t *testing.T) {
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	fakeBin(t, bin, "kubectl", log, ``)
	fakeBin(t, bin, "systemctl", log, ``)
	fakeBin(t, bin, "nft", log, ``)
	fakeBin(t, bin, "haproxy", log, ``)
	out, err := runEdgeScript(t, "db-entry.sh", bin, "DB_ENTRY_ADDRESS=203.0.113.7", "DB_ENTRY_CONTEXT=core",
		"DB_ENTRY_NODE_PORT=30545", "DB_ENTRY_HEALTH_NODE_PORT=30546", "DB_ENTRY_UNIT_DIR="+t.TempDir(), "DB_ENTRY_CONFIG_DIR="+t.TempDir())
	if err == nil || !strings.Contains(out, "no worker node") {
		t.Errorf("db-entry.sh accepted a cluster without workers: %v\n%s", err, out)
	}
}

func TestTheStagingHostOpensAndServesTheDatabaseEntry(t *testing.T) {
	tasks := readRepoFile(t, "taskfiles", "staging.yml")
	for _, want := range []string{
		"ufw allow 5432/tcp",
		"infra/staging/edge/db-certificate.sh",
		"infra/staging/edge/db-entry.sh",
		"infra/staging/systemd/loop-runtime-db-certificate.timer",
		"DB_ENTRY_NODE_PORT=30545",
		"DB_ENTRY_HEALTH_NODE_PORT=30546",
	} {
		if !strings.Contains(tasks, want) {
			t.Errorf("taskfiles/staging.yml lacks %q", want)
		}
	}
	timer := readRepoFile(t, "infra", "staging", "systemd", "loop-runtime-db-certificate.timer")
	if !strings.Contains(timer, "OnCalendar=") || !strings.Contains(timer, "Persistent=true") {
		t.Error("loop-runtime-db-certificate.timer has no schedule")
	}
	// Measured 2026-12-03: without the emulator's environment, kubectl's EKS token call
	// failed with NoCredentials and the Secret was never written.
	service := readRepoFile(t, "infra", "staging", "systemd", "loop-runtime-db-certificate.service")
	for _, want := range []string{"Environment=KUBECONFIG=", "Environment=AWS_CONFIG_FILE=", "Environment=AWS_SHARED_CREDENTIALS_FILE=", "Environment=AWS_ENDPOINT_URL="} {
		if !strings.Contains(service, want) {
			t.Errorf("loop-runtime-db-certificate.service lacks %s", want)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A task Task calls does not inherit its caller's environment, and deploy.sh runs
// `task staging:db-entry` with none of its own. Without the kubeconfig and the emulator's
// credentials, listing the core workers failed with "context was not found" and the
// 1d588e4 deploy stopped there.
func TestTheDatabaseEntryTaskCarriesTheClusterEnvironment(t *testing.T) {
	var taskfile struct {
		Tasks map[string]struct {
			Env map[string]string `yaml:"env"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "taskfiles", "staging.yml")), &taskfile); err != nil {
		t.Fatalf("parse taskfiles/staging.yml: %v", err)
	}
	task, ok := taskfile.Tasks["db-entry"]
	if !ok {
		t.Fatal("taskfiles/staging.yml has no db-entry task")
	}
	for _, name := range []string{"KUBECONFIG", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "AWS_CA_BUNDLE", "AWS_ENDPOINT_URL", "AWS_REGION"} {
		if task.Env[name] == "" {
			t.Errorf("the db-entry task does not set %s", name)
		}
	}
}
