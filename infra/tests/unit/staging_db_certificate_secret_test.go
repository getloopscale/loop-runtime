// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The TLS Secret of the customer database host survives a rebuild. The nightly rebuild
// recreates the core cluster, and the Secret went with it: only the certificate timer wrote it
// again, at 04:47 and 16:47, so from 06:00 on the database proxy could not mount it, never
// became ready, and every deploy of the day failed on `loopdatabases-proxy` with
// "UPGRADE FAILED: context deadline exceeded" (2026-12-08, deploy of c24cd99). lego keeps the
// certificate on the host across rebuilds, so `task staging:platform` writes the Secret from it
// before the core sync that installs the proxy.

func keptCertificate(t *testing.T, host string) string {
	t.Helper()
	lego := t.TempDir()
	dir := filepath.Join(lego, "certificates")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".crt", ".key"} {
		if err := os.WriteFile(filepath.Join(dir, host+ext), []byte("pem"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return lego
}

func dbCertificateSecretEnv(lego string) []string {
	return []string{
		"EDGE_DB_HOST=db.example.test", "EDGE_LEGO_DIR=" + lego, "DB_CERT_CONTEXT=core",
		"DB_CERT_NAMESPACE=loop-runtime-tenant-databases", "DB_CERT_SECRET=tenant-postgres-public-tls",
		"DB_CERT_POOLER=tenant-postgres-1-pooler",
	}
}

func TestTheDatabaseCertificateSecretIsWrittenIntoARebuiltCluster(t *testing.T) {
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	lego := keptCertificate(t, "db.example.test")
	// A rebuilt cluster: no namespace yet and no Pooler, which the core sync creates.
	fakeBin(t, bin, "kubectl", log, `case "$*" in
  *"get pooler"*) echo 'Error from server (NotFound): poolers "tenant-postgres-1-pooler" not found' >&2; exit 1 ;;
esac
cat >/dev/null`)

	out, err := runEdgeScript(t, "db-certificate-secret.sh", bin, dbCertificateSecretEnv(lego)...)
	if err != nil {
		t.Fatalf("db-certificate-secret.sh: %v\n%s", err, out)
	}
	calls := readFile(t, log)
	for _, want := range []string{
		"kubectl --context core create namespace loop-runtime-tenant-databases --dry-run=client -o yaml",
		"kubectl --context core -n loop-runtime-tenant-databases create secret tls tenant-postgres-public-tls --cert=" + lego + "/certificates/db.example.test.crt",
		"kubectl --context core apply -f -",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("no call %q in:\n%s", want, calls)
		}
	}
	// The core sync creates the Pooler with the Secret in place; there is nothing to reload.
	if strings.Contains(calls, "annotate pooler") {
		t.Errorf("annotated a Pooler that does not exist yet:\n%s", calls)
	}
}

func TestTheDatabaseCertificateSecretReloadsAnExistingPooler(t *testing.T) {
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	lego := keptCertificate(t, "db.example.test")
	fakeBin(t, bin, "kubectl", log, `case "$*" in
  *"get secret"*) echo 4242; exit 0 ;;
  *"get pooler"*) exit 0 ;;
esac
cat >/dev/null`)

	out, err := runEdgeScript(t, "db-certificate-secret.sh", bin, dbCertificateSecretEnv(lego)...)
	if err != nil {
		t.Fatalf("db-certificate-secret.sh: %v\n%s", err, out)
	}
	want := "kubectl --context core -n loop-runtime-tenant-databases annotate pooler tenant-postgres-1-pooler loopscale.dev/client-tls-version=4242 --overwrite"
	if calls := readFile(t, log); !strings.Contains(calls, want) {
		t.Errorf("no call %q in:\n%s", want, calls)
	}
}

func TestTheDatabaseCertificateSecretFailsWithoutAKeptCertificate(t *testing.T) {
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	fakeBin(t, bin, "kubectl", log, `cat >/dev/null`)

	out, err := runEdgeScript(t, "db-certificate-secret.sh", bin, dbCertificateSecretEnv(t.TempDir())...)
	if err == nil {
		t.Fatalf("db-certificate-secret.sh succeeded with no certificate:\n%s", out)
	}
	// A new host has no certificate until the certificate service issues one; say so.
	if !strings.Contains(out, "loop-runtime-db-certificate.service") {
		t.Errorf("the error does not name the service that issues the certificate:\n%s", out)
	}
	if _, statErr := os.Stat(log); statErr == nil && strings.Contains(readFile(t, log), "apply") {
		t.Error("applied something without a certificate")
	}
}

func TestStagingPlatformWritesTheDatabaseCertificateBeforeTheCoreSync(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	taskfile := string(data)
	platform := strings.Index(taskfile, "\n  platform:\n")
	if platform < 0 {
		t.Fatal("taskfiles/staging.yml has no platform task")
	}
	body := taskfile[platform:]
	secret := strings.Index(body, "bash infra/staging/edge/db-certificate-secret.sh")
	core := strings.Index(body, "-f infra/helmfile/core.helmfile.yaml.gotmpl")
	if secret < 0 {
		t.Fatal("task staging:platform never runs infra/staging/edge/db-certificate-secret.sh")
	}
	if core < 0 || secret > core {
		t.Error("the database certificate Secret must be written before the core sync installs the proxy that mounts it")
	}
}

func TestTheCertificateTimerAndTheEdgeTaskShipTheSecretWriter(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	// db-certificate.sh calls the writer next to it, so both are installed together.
	if !strings.Contains(string(data), "install -m 0755 infra/staging/edge/db-certificate.sh infra/staging/edge/db-certificate-secret.sh /usr/local/lib/loop-runtime-staging/") {
		t.Error("task staging:edge does not install db-certificate-secret.sh next to db-certificate.sh")
	}
}
