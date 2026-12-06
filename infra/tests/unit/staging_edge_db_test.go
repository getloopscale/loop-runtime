// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The public entry of customer databases (getloopscale/loop-runtime#271): the host forwards
// its public 5432 to Traefik's postgres entry point, and PgBouncer presents a Let's Encrypt
// certificate for db.staging.getloopscale.app that the host issues and writes as a Secret.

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

func TestTheDatabaseEntryForwardsThePublicAddressToTraefiksNodePort(t *testing.T) {
	bin, log, units := t.TempDir(), filepath.Join(t.TempDir(), "calls"), t.TempDir()
	fakeBin(t, bin, "kubectl", log, `echo 10.40.144.4; echo 10.40.128.13`)
	fakeBin(t, bin, "systemctl", log, ``)
	fakeBin(t, bin, "nft", log, ``)

	out, err := runEdgeScript(t, "db-entry.sh", bin, "DB_ENTRY_ADDRESS=203.0.113.7", "DB_ENTRY_CONTEXT=core",
		"DB_ENTRY_NODE_PORT=30543", "DB_ENTRY_UNIT_DIR="+units)
	if err != nil {
		t.Fatalf("db-entry.sh: %v\n%s", err, out)
	}
	socket := readFile(t, filepath.Join(units, "loop-runtime-db-entry.socket.d", "address.conf"))
	if socket != "[Socket]\nListenStream=\nListenStream=203.0.113.7:5432\n" {
		t.Errorf("the socket drop-in listens elsewhere than the public address alone:\n%s", socket)
	}
	target := readFile(t, filepath.Join(units, "loop-runtime-db-entry.service.d", "target.conf"))
	if !strings.Contains(target, "ExecStart=\nExecStart=/usr/lib/systemd/systemd-socket-proxyd 10.40.144.4:30543\n") {
		t.Errorf("the service drop-in does not forward to the first worker's node port:\n%s", target)
	}
	calls := readFile(t, log)
	if !strings.Contains(calls, "!node-role.kubernetes.io/control-plane") {
		t.Errorf("the node is not picked among workers:\n%s", calls)
	}
	if !strings.Contains(calls, "nft -f "+filepath.Join(repoRoot(), "infra/staging/edge/db-entry.nft")) {
		t.Errorf("db-entry.sh does not load the per-source limits:\n%s", calls)
	}
}

// The host is the only hop that sees a client's own address: systemd-socket-proxyd opens a
// new connection to Traefik, so a per-source limit in Traefik would count every client as
// one. The limits live in nftables, ahead of ufw's chains.
func TestTheDatabaseEntryLimitsEachSourceAddress(t *testing.T) {
	rules := readRepoFile(t, "infra", "staging", "edge", "db-entry.nft")
	for _, want := range []string{
		"table inet loop_runtime_db_entry",
		"delete table inet loop_runtime_db_entry",
		"hook input priority filter - 10",
		"tcp dport 5432 ct state new add @db_entry_conns { ip saddr ct count over 32 }",
		"tcp dport 5432 ct state new update @db_entry_rate { ip saddr limit rate over 10/second burst 20 packets }",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("db-entry.nft lacks %q", want)
		}
	}
}

func TestTheDatabaseEntryRefusesAClusterWithoutWorkers(t *testing.T) {
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	fakeBin(t, bin, "kubectl", log, ``)
	fakeBin(t, bin, "systemctl", log, ``)
	fakeBin(t, bin, "nft", log, ``)
	out, err := runEdgeScript(t, "db-entry.sh", bin, "DB_ENTRY_ADDRESS=203.0.113.7", "DB_ENTRY_CONTEXT=core",
		"DB_ENTRY_NODE_PORT=30543", "DB_ENTRY_UNIT_DIR="+t.TempDir())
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
		"infra/staging/systemd/loop-runtime-db-entry.socket",
		"infra/staging/systemd/loop-runtime-db-certificate.timer",
		"DB_ENTRY_NODE_PORT=30543",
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
