// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// chartMirrorHarness stubs helmfile, helm and aws for infra/staging/chart-mirror.sh. helmfile
// lists one upstream chart, cert-manager v1.15.3; helm pull writes a package with the given
// content; every helm and aws call is recorded.
func chartMirrorHarness(t *testing.T, packageContent string) (bin, calls string) {
	t.Helper()
	bin = t.TempDir()
	calls = filepath.Join(bin, "calls")
	writeStub(t, bin, "helmfile", `case " $* " in
  *" list "*) echo '[{"chart":"jetstack/cert-manager","version":"v1.15.3"}]' ;;
  *" build "*) printf 'repositories:\n- name: jetstack\n  url: https://charts.jetstack.io\n' ;;
esac
`)
	writeStub(t, bin, "helm", `echo "helm $*" >>"`+calls+`"
case "$1 $2" in
  "registry login") cat >/dev/null ;;
  "show chart") exit 1 ;;
esac
if [ "$1" = pull ]; then
  while [ $# -gt 0 ]; do [ "$1" = --destination ] && dest=$2; shift; done
  printf '%s' '`+packageContent+`' >"$dest/cert-manager-v1.15.3.tgz"
fi
exit 0
`)
	writeStub(t, bin, "aws", `echo "aws $*" >>"`+calls+`"; echo ecr-token`)
	return bin, calls
}

func runChartMirror(t *testing.T, bin string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"infra/staging/chart-mirror.sh"}, args...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func writeChartLock(t *testing.T, line string) string {
	t.Helper()
	lock := filepath.Join(t.TempDir(), "preprod.charts.lock")
	if err := os.WriteFile(lock, []byte("# test\n"+line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return lock
}

var preprodPushEnv = []string{"CHART_MIRROR_ENV=preprod", "CHART_MIRROR_USERNAME=AWS", "CHART_MIRROR_TOKEN=unused"}

// Pre-prod's mirror only takes a package whose sha256 is the one git records (#644): a tag
// moved upstream must not reach the clusters through the mirror.
func TestChartMirrorPushRefusesAPackageTheLockDoesNotRecord(t *testing.T) {
	bin, calls := chartMirrorHarness(t, "moved upstream")
	lock := writeChartLock(t, "cert-manager v1.15.3 "+sha256Hex([]byte("the reviewed package")))
	out, err := runChartMirror(t, bin, append(preprodPushEnv, "CHART_MIRROR_LOCK="+lock), "push")
	if err == nil {
		t.Fatalf("a package with another sha256 was accepted:\n%s", out)
	}
	if !strings.Contains(out, "cert-manager v1.15.3") || !strings.Contains(out, sha256Hex([]byte("moved upstream"))) {
		t.Errorf("the failure must name the chart and the sha256 it got, got:\n%s", out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "helm push") {
		t.Errorf("the package was pushed:\n%s", data)
	}
}

func TestChartMirrorPushRefusesAChartTheLockLacks(t *testing.T) {
	bin, calls := chartMirrorHarness(t, "a package")
	lock := writeChartLock(t, "traefik 28.3.0 "+sha256Hex([]byte("a package")))
	out, err := runChartMirror(t, bin, append(preprodPushEnv, "CHART_MIRROR_LOCK="+lock), "push")
	if err == nil || !strings.Contains(out, "cert-manager v1.15.3 is not in") {
		t.Fatalf("a chart missing from the lock must fail and be named, got err %v:\n%s", err, out)
	}
	if data, _ := os.ReadFile(calls); strings.Contains(string(data), "helm push") {
		t.Errorf("the package was pushed:\n%s", data)
	}
}

func TestChartMirrorPushCopiesAPackageTheLockRecords(t *testing.T) {
	bin, calls := chartMirrorHarness(t, "the reviewed package")
	lock := writeChartLock(t, "cert-manager v1.15.3 "+sha256Hex([]byte("the reviewed package")))
	out, err := runChartMirror(t, bin, append(preprodPushEnv, "CHART_MIRROR_LOCK="+lock), "push")
	if err != nil {
		t.Fatalf("chart-mirror.sh push: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{
		"helm registry login 697741969364.dkr.ecr.us-east-1.amazonaws.com -u AWS --password-stdin",
		"helm push",
		"oci://697741969364.dkr.ecr.us-east-1.amazonaws.com/loopscale-charts",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("calls lack %q:\n%s", want, data)
		}
	}
}

// The pre-prod runner logs helm in to the ECR mirror with the token of its own AWS identity.
func TestChartMirrorLoginUsesECRForAnECRMirror(t *testing.T) {
	bin, calls := chartMirrorHarness(t, "")
	out, err := runChartMirror(t, bin, []string{"CHART_MIRROR_ENV=preprod", "GHCR_PULL_FILE=/nonexistent"}, "login")
	if err != nil {
		t.Fatalf("chart-mirror.sh login: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(calls)
	for _, want := range []string{
		"aws ecr get-login-password --region us-east-1",
		"helm registry login 697741969364.dkr.ecr.us-east-1.amazonaws.com -u AWS --password-stdin",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("calls lack %q:\n%s", want, data)
		}
	}
}

// chart-mirror.yml fills pre-prod's ECR mirror on develop through the loopscale-chart-mirror role,
// by OIDC, with no stored key. The account, region and mirror come from the environment file,
// so the workflow names no account of its own.
func TestChartMirrorWorkflowFillsThePreprodECRMirrorThroughOIDC(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), ".github/workflows/chart-mirror.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`\b\d{12}\b`).Match(data) {
		t.Error("chart-mirror.yml names an AWS account; it must read it from infra/helmfile/environments/preprod.yaml")
	}
	var wf struct {
		Jobs map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Uses string            `yaml:"uses"`
				Run  string            `yaml:"run"`
				Env  map[string]string `yaml:"env"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatal(err)
	}
	job, ok := wf.Jobs["preprod"]
	if !ok {
		t.Fatal("chart-mirror.yml has no preprod job")
	}
	if job.Permissions["id-token"] != "write" {
		t.Errorf("the preprod job cannot ask for an OIDC token: permissions %v", job.Permissions)
	}
	var assumes, pushes, locksTools bool
	for _, s := range job.Steps {
		if strings.HasPrefix(s.Uses, "aws-actions/configure-aws-credentials@") {
			assumes = strings.Contains(s.With["role-to-assume"], "steps.") && !strings.Contains(s.With["role-to-assume"], "arn:aws")
		}
		if strings.Contains(s.Run, "chart-mirror.sh push") {
			pushes = s.Env["CHART_MIRROR_ENV"] == "preprod" && s.Env["CHART_MIRROR_USERNAME"] == "AWS" &&
				strings.Contains(s.Run, "aws ecr get-login-password")
		}
		if strings.Contains(s.Run, "infra/tools/install-tools.sh infra/tools/tools.lock") {
			locksTools = true
		}
	}
	if !assumes {
		t.Error("the preprod job does not assume a role derived from the environment file with configure-aws-credentials")
	}
	if !pushes {
		t.Error("the preprod job does not run chart-mirror.sh push for preprod as AWS with an ECR token")
	}
	if !locksTools {
		t.Error("the preprod job does not take its tools from infra/tools/tools.lock")
	}
}
