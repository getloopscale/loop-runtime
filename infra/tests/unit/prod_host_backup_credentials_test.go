// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The session the stub signing helper hands out. No test output may carry any of it.
const (
	backupTestKeyID   = "ASIABACKUPTESTKEYID00"
	backupTestSecret  = "secret-access-key-of-the-test"
	backupTestSession = "session-token-of-the-test"
)

// backupCredentialsCommands: the signing helper prints $STUB/session (or fails when
// $STUB/helper-fails exists) and records its flags; k3s kubectl keeps what it is given in
// $STUB/applied; curl serves $STUB/helper as the release; systemctl records its calls.
var backupCredentialsCommands = map[string]string{
	"k3s": `echo "k3s $1 $2 $3 $4 $5" >>"$STUB/calls"; cat >"$STUB/applied"`,
	"curl": `echo "curl $*" >>"$STUB/calls"
out=""; while (($#)); do [[ $1 == -o ]] && { out="$2"; shift; }; shift; done
cp "$STUB/helper" "$out"`,
	"systemctl": `echo "systemctl $*" >>"$STUB/calls"`,
}

const backupSigningHelper = `#!/usr/bin/env bash
echo "aws_signing_helper $*" >>"$STUB/calls"
[[ -e $STUB/helper-fails ]] && { echo "AccessDeniedException: untrusted certificate" >&2; exit 1; }
cat "$STUB/session"
`

type backupHost struct {
	stub clusterStub
	root string
}

func newBackupHost(t *testing.T) backupHost {
	t.Helper()
	session := `{"Version":1,"AccessKeyId":"` + backupTestKeyID + `","SecretAccessKey":"` + backupTestSecret +
		`","SessionToken":"` + backupTestSession + `","Expiration":"2026-12-29T16:00:00Z"}`
	h := backupHost{
		stub: newClusterStub(t, backupCredentialsCommands, map[string]string{"session": session, "helper": backupSigningHelper}),
		root: t.TempDir(),
	}
	return h
}

func (h backupHost) run(args ...string) (string, error) {
	h.stub.t.Helper()
	sum := sha256.Sum256([]byte(h.stub.file("helper")))
	cmd := exec.Command("bash", append([]string{filepath.Join("infra", "prod-host", "backup-credentials.sh")}, args...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.stub.dir,
		"HOST_ROOT="+h.root, "TEST_SIGNING_HELPER_SHA256="+hex.EncodeToString(sum[:]))
	out, err := cmd.CombinedOutput()
	for _, value := range []string{backupTestSecret, backupTestSession, backupTestKeyID} {
		if strings.Contains(string(out), value) {
			h.stub.t.Errorf("backup-credentials.sh %v printed a credential:\n%s", args, out)
		}
	}
	return string(out), err
}

func (h backupHost) path(p string) string { return filepath.Join(h.root, p) }

// ready puts on the host what refresh needs: the config, an enrolled key pair and the helper.
func (h backupHost) ready(t *testing.T) {
	t.Helper()
	if out, err := h.run("enroll"); err != nil {
		t.Fatalf("enroll: %v\n%s", err, out)
	}
	if out, err := h.run("install-helper"); err != nil {
		t.Fatalf("install-helper: %v\n%s", err, out)
	}
	config := "TRUST_ANCHOR_ARN=arn:aws:rolesanywhere:us-east-1:303316376572:trust-anchor/a\n" +
		"PROFILE_ARN=arn:aws:rolesanywhere:us-east-1:303316376572:profile/p\n" +
		"ROLE_ARN=arn:aws:iam::303316376572:role/loopscale/loop-runtime-prod-host/loop-runtime-prod-host-postgres-backup-writer\n" +
		"SECRET_NAMESPACE=loop-runtime-data-plane\nSECRET_NAME=platform-postgres-backup-credentials\n"
	if err := os.WriteFile(h.path("etc/loopscale-prod/backup-credentials.env"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBackupEnrollKeepsTheClientKeyAndDestroysTheCAKey(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}
	h := newBackupHost(t)
	out, err := h.run("enroll")
	if err != nil {
		t.Fatalf("enroll: %v\n%s", err, out)
	}
	if !strings.HasPrefix(out, "-----BEGIN CERTIFICATE-----") || strings.Contains(out, "PRIVATE KEY") {
		t.Fatalf("enroll must print the CA certificate and no key:\n%s", out)
	}
	pki := h.path("etc/loopscale-prod/backup-pki")
	info, err := os.Stat(filepath.Join(pki, "client.key"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("client.key: %v, mode %v, want 0600", err, info)
	}
	entries, _ := os.ReadDir(pki)
	for _, e := range entries {
		if e.Name() != "client.key" && strings.HasSuffix(e.Name(), ".key") {
			t.Errorf("enroll left %s: the CA's key must not survive", e.Name())
		}
	}
	subject, err := exec.Command("openssl", "x509", "-in", filepath.Join(pki, "client.crt"), "-noout", "-subject", "-issuer", "-nameopt", "RFC2253").Output()
	if err != nil {
		t.Fatal(err)
	}
	// The role trusts this CN, issued by <CN>-ca (infra-modules security/s3-prefix-writer).
	// OpenSSL's default name format changes between releases ("CN = x" in 3.0, "CN=x" on the
	// CI runner), so the names are printed in RFC 2253, which is fixed.
	want := "subject=CN=loop-runtime-prod-host-postgres-backup,O=LoopScale\n" +
		"issuer=CN=loop-runtime-prod-host-postgres-backup-ca,O=LoopScale\n"
	if string(subject) != want {
		t.Errorf("client certificate subject and issuer:\n%s\nwant:\n%s", subject, want)
	}
	if out, err := exec.Command("openssl", "verify", "-CAfile", filepath.Join(pki, "ca.crt"), filepath.Join(pki, "client.crt")).CombinedOutput(); err != nil {
		t.Errorf("the client certificate does not chain to the printed CA: %v\n%s", err, out)
	}

	if out, err := h.run("enroll"); err == nil || !strings.Contains(out, "--rotate") {
		t.Errorf("a second enroll without --rotate must refuse: err = %v\n%s", err, out)
	}
}

func TestBackupRefreshWritesTheSessionToTheSecretOnly(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}
	h := newBackupHost(t)
	h.ready(t)
	out, err := h.run("refresh")
	if err != nil {
		t.Fatalf("refresh: %v\n%s", err, out)
	}
	var secret struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(h.stub.file("applied")), &secret); err != nil {
		t.Fatalf("kubectl was not given a Secret: %v", err)
	}
	if secret.Kind != "Secret" || secret.Metadata.Namespace != "loop-runtime-data-plane" || secret.Metadata.Name != "platform-postgres-backup-credentials" {
		t.Errorf("applied %s %s/%s", secret.Kind, secret.Metadata.Namespace, secret.Metadata.Name)
	}
	want := map[string]string{"ACCESS_KEY_ID": backupTestKeyID, "ACCESS_SECRET_KEY": backupTestSecret, "ACCESS_SESSION_TOKEN": backupTestSession}
	for key, value := range want {
		got, _ := base64.StdEncoding.DecodeString(secret.Data[key])
		if string(got) != value {
			t.Errorf("Secret key %s does not hold the session's value", key)
		}
	}
	calls := h.stub.calls()
	if !strings.Contains(calls, "--session-duration 3600") || !strings.Contains(calls, "--private-key "+h.path("etc/loopscale-prod/backup-pki/client.key")) {
		t.Errorf("the helper must buy a one hour session with the enrolled key:\n%s", calls)
	}
	// Nothing of the session reaches the disk outside the stub's kubectl.
	_ = filepath.Walk(h.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), backupTestSession) {
				t.Errorf("%s holds the session token", p)
			}
		}
		return nil
	})
}

func TestBackupRefreshLeavesTheSecretWhenTheHelperFails(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}
	h := newBackupHost(t)
	h.ready(t)
	if err := os.WriteFile(filepath.Join(h.stub.dir, "helper-fails"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := h.run("refresh")
	if err == nil {
		t.Fatalf("refresh with a failing helper succeeded:\n%s", out)
	}
	if applied := h.stub.file("applied"); strings.Contains(applied, "Secret") {
		t.Errorf("a failed session replaced the Secret: %s", applied)
	}
}

func TestBackupInstallHelperRefusesABinaryThatIsNotThePinnedRelease(t *testing.T) {
	h := newBackupHost(t)
	cmd := exec.Command("bash", filepath.Join("infra", "prod-host", "backup-credentials.sh"), "install-helper")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.stub.dir,
		"HOST_ROOT="+h.root, "TEST_SIGNING_HELPER_SHA256="+strings.Repeat("0", 64))
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "want "+strings.Repeat("0", 64)) {
		t.Fatalf("install-helper with a tampered binary: err = %v\n%s", err, out)
	}
	if _, err := os.Stat(h.path("usr/local/bin/aws_signing_helper")); !os.IsNotExist(err) {
		t.Errorf("the tampered binary was installed: %v", err)
	}
}

// install-timer puts the versioned ARNs in place, so nothing on the host is written by hand.
func TestBackupInstallTimerInstallsTheVersionedConfig(t *testing.T) {
	h := newBackupHost(t)
	cmd := exec.Command("bash", filepath.Join("infra", "prod-host", "backup-credentials.sh"), "install-timer")
	cmd.Dir = repoRoot()
	sum := sha256.Sum256([]byte(h.stub.file("helper")))
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(h.stub.dir, "bin")+":"+os.Getenv("PATH"), "STUB="+h.stub.dir,
		"HOST_ROOT="+h.root, "TEST_SIGNING_HELPER_SHA256="+hex.EncodeToString(sum[:]))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install-timer: %v\n%s", err, out)
	}
	want, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "prod-host", "backup-credentials.env"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(h.path("etc/loopscale-prod/backup-credentials.env"))
	if err != nil || string(got) != string(want) {
		t.Fatalf("installed config differs from infra/prod-host/backup-credentials.env: %v", err)
	}
	for _, key := range []string{"TRUST_ANCHOR_ARN=arn:aws:rolesanywhere:", "PROFILE_ARN=arn:aws:rolesanywhere:", "ROLE_ARN=arn:aws:iam::", "SECRET_NAMESPACE=loop-runtime-data-plane", "SECRET_NAME=platform-postgres-backup-credentials"} {
		if !strings.Contains(string(got), "\n"+key) {
			t.Errorf("the config sets no %s", key)
		}
	}
	if !strings.Contains(h.stub.calls(), "systemctl enable --now --quiet loopscale-prod-backup-credentials.timer") {
		t.Errorf("the timer was not enabled:\n%s", h.stub.calls())
	}
}
