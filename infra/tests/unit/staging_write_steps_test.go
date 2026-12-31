// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The write steps the staging deploy runs through on-change.sh: what each writes, and the
// `versions` probe that tells on-change.sh what the cluster or the emulator holds, never a value.

func runStagingScript(t *testing.T, bin string, env []string, script string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), script)}, args...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestHostSecretsWritesEachKeptSecretAndCreatesTheMissingOnes(t *testing.T) {
	bin, kept := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	writeStub(t, bin, "aws", `echo "aws $*" >>"`+calls+`"
case "$*" in
  *"describe-secret --secret-id loop-runtime/staging/resend"*) exit 254 ;;
esac
`)
	for _, name := range []string{"ghcr-pull", "resend", "stripe"} {
		if err := os.WriteFile(filepath.Join(kept, name+".json"), []byte(`{"k":"v"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runStagingScript(t, bin, []string{"HOST_SECRETS_DIR=" + kept}, "infra/staging/host-secrets.sh")
	if err != nil {
		t.Fatalf("host-secrets.sh: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	got := string(data)
	for _, want := range []string{
		"put-secret-value --secret-id loop-runtime/staging/ghcr-pull --secret-string file://" + kept + "/ghcr-pull.json",
		"create-secret --name loop-runtime/staging/resend --kms-key-id alias/loop-runtime-staging",
		"put-secret-value --secret-id loop-runtime/staging/stripe",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q among the calls:\n%s", want, got)
		}
	}
	if strings.Contains(got, "staging/github-app --secret-string") || !strings.Contains(out, "no "+kept+"/github-app.json") {
		t.Errorf("a secret without its kept file must be left alone with a warning:\n%s\n%s", got, out)
	}
}

func TestHostSecretsVersionsPrintsNoValue(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "aws", `case "$*" in
  *"describe-secret"*"--query VersionIdsToStages"*) echo '{"v-2":["AWSCURRENT"],"v-1":["AWSPREVIOUS"]}' ;;
  *) echo "unexpected aws call: $*" >&2; exit 3 ;;
esac`)
	out, err := runStagingScript(t, bin, nil, "infra/staging/host-secrets.sh", "versions")
	if err != nil {
		t.Fatalf("host-secrets.sh versions: %v\n%s", err, out)
	}
	if n := strings.Count(out, `{"v-1":["AWSPREVIOUS"],"v-2":["AWSCURRENT"]}`); n != 4 {
		t.Errorf("want the sorted versions of the four secrets, got:\n%s", out)
	}
}

func TestEmulatorCAWritesBothConfigMapsAndReadsTheirVersions(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	// apply reads the manifest from stdin like kubectl does: a stub that left it unread made the
	// writer of the pipe exit 141 (SIGPIPE) now and then.
	writeStub(t, bin, "kubectl", `echo "kubectl $*" >>"`+calls+`"
case "$*" in *"get configmap"*) echo 41 ;; *"--dry-run=client"*) echo "kind: ConfigMap" ;; *"apply -f -"*) cat >/dev/null ;; esac`)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte("-----BEGIN CERTIFICATE-----\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runStagingScript(t, bin, nil, "infra/staging/emulator-ca.sh", "core", ca); err != nil {
		t.Fatalf("emulator-ca.sh: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{
		"-n loop-runtime-tenant-databases create configmap loopdatabases-proxy-emulator-ca --from-file=ca.pem=" + ca,
		"-n loop-runtime-system create configmap loop-runtime-api-store-emulator-ca --from-file=ca.pem=" + ca,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %q among the calls:\n%s", want, data)
		}
	}
	out, err := runStagingScript(t, bin, nil, "infra/staging/emulator-ca.sh", "versions", "core")
	if err != nil || strings.Count(out, " 41\n") != 2 {
		t.Errorf("emulator-ca.sh versions core: %v, want both ConfigMaps' versions:\n%s", err, out)
	}
}

func TestEmulatorCAVersionsFailsWhileAConfigMapIsMissing(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "kubectl", `case "$*" in *"loop-runtime-api-store-emulator-ca"*) echo "not found" >&2; exit 1 ;; *) echo 41 ;; esac`)
	if out, err := runStagingScript(t, bin, nil, "infra/staging/emulator-ca.sh", "versions", "core"); err == nil {
		t.Fatalf("a missing ConfigMap must make the probe fail, so the step runs:\n%s", out)
	}
}

func TestCellMiddlewaresVersionsFailsWithoutTheRateLimit(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "kubectl", `case "$*" in
  *"--context cell-1"*"get middleware rate-limit"*) echo "not found" >&2; exit 1 ;;
  *"get middleware rate-limit"*) echo middleware.traefik.io/rate-limit ;;
  *"get middleware"*) printf 'rate-limit=7 body-limit=9 ' ;;
esac`)
	out, err := runStagingScript(t, bin, nil, "infra/staging/cell-middlewares.sh", "versions", "cell-0")
	if err != nil || !strings.Contains(out, "cell-0 rate-limit=7 body-limit=9") {
		t.Errorf("cell-middlewares.sh versions cell-0: %v, want its middlewares and versions:\n%s", err, out)
	}
	if out, err := runStagingScript(t, bin, nil, "infra/staging/cell-middlewares.sh", "versions", "cell-0", "cell-1"); err == nil {
		t.Errorf("a cell without traefik/rate-limit must make the probe fail, so the step runs:\n%s", out)
	}
}

func TestDatabaseCertificateVersionsFailsWhileThePoolerIsMissing(t *testing.T) {
	bin := t.TempDir()
	writeStub(t, bin, "kubectl", `case "$*" in
  *"get secret"*) echo 12 ;;
  *"get pooler"*) [ -f "`+bin+`/pooler" ] || { echo "not found" >&2; exit 1; }; echo 12 ;;
esac`)
	env := dbCertificateSecretEnv(t.TempDir())
	if out, err := runStagingScript(t, bin, env, "infra/staging/edge/db-certificate-secret.sh", "versions"); err == nil {
		t.Fatalf("a missing pooler must make the probe fail, so the step runs once it exists:\n%s", out)
	}
	if err := os.WriteFile(filepath.Join(bin, "pooler"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runStagingScript(t, bin, env, "infra/staging/edge/db-certificate-secret.sh", "versions")
	if err != nil || out != "12\n12\n" {
		t.Errorf("db-certificate-secret.sh versions: %v, want the Secret's version and the pooler's:\n%q", err, out)
	}
}
