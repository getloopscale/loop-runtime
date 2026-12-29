// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Staging reads its charts from the OCI mirror on the company forge (#302), which needs a
// login. The platform task, which both the rebuild and every deploy run, logs helm in
// before its first helmfile sync, including the one infra/staging/openbao.sh runs.
func TestStagingPlatformLogsHelmInToTheChartMirrorBeforeAnySync(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	login := strings.Index(text, "bash infra/staging/chart-mirror.sh login")
	if login < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/chart-mirror.sh login")
	}
	for _, first := range []string{"infra/staging/sync-changed.sh helmfile", "infra/staging/openbao.sh"} {
		i := strings.Index(text, first)
		if i < 0 {
			t.Fatalf("taskfiles/staging.yml no longer runs %s: the pattern is stale", first)
		}
		if login > i {
			t.Errorf("chart-mirror.sh login runs after the first %s", first)
		}
	}
}

// chart-mirror.sh push ends with exit 0 once every chart is in the mirror. Its first run on
// the forge copied all of them and then failed in the EXIT trap, which read a variable local
// to the function that had already returned (set -u), so the job went red with the work done.
func TestChartMirrorPushSucceedsWhenThereIsNothingToCopy(t *testing.T) {
	bin := t.TempDir()
	stub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// helmfile list prints no release; helm accepts the login.
	stub("helmfile", `case " $* " in *" list "*) echo "[]" ;; esac`)
	stub("helm", "cat >/dev/null; exit 0")
	cmd := exec.Command("bash", "infra/staging/chart-mirror.sh", "push")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CHART_MIRROR_USERNAME=ci", "CHART_MIRROR_TOKEN=unused")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chart-mirror.sh push: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "0 copied, 0 already in") {
		t.Errorf("chart-mirror.sh push did not report its count:\n%s", out)
	}
}

// CI fills the mirror on GHCR with the run's own token: push logs in to the registry
// CHART_MIRROR names, as CHART_MIRROR_USERNAME, and checks and pushes the charts there.
func TestChartMirrorPushWritesToTheRegistryItIsGiven(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "helm.calls")
	stub := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// One release whose chart comes from an upstream repository and is already in the mirror.
	stub("helmfile", `case " $* " in
  *" list "*) echo '[{"chart":"jetstack/cert-manager","version":"v1.15.3"}]' ;;
  *" build "*) printf 'repositories:\n- name: jetstack\n  url: https://charts.jetstack.io\n' ;;
esac`)
	stub("helm", `echo "$*" >>"`+calls+`"; case "$1 $2" in "registry login") cat >/dev/null ;; esac; exit 0`)
	cmd := exec.Command("bash", "infra/staging/chart-mirror.sh", "push")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"),
		"CHART_MIRROR=ghcr.io/example/charts", "CHART_MIRROR_USERNAME=ci-actor", "CHART_MIRROR_TOKEN=unused",
		// No version staged ahead: the count below is the installed release's alone.
		"CHART_MIRROR_AHEAD_LOCK="+writeChartLock(t, ""))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chart-mirror.sh push: %v\n%s", err, out)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("helm was never called: %v\n%s", err, out)
	}
	got := string(data)
	for _, want := range []string{
		"registry login ghcr.io -u ci-actor --password-stdin",
		"show chart oci://ghcr.io/example/charts/cert-manager --version v1.15.3",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("helm calls lack %q:\n%s", want, got)
		}
	}
	if !strings.Contains(string(out), "0 copied, 1 already in ghcr.io/example/charts") {
		t.Errorf("chart-mirror.sh push did not report its count for the given registry:\n%s", out)
	}
}

// The mirror job runs on GitHub, with no forge variable to wait for: it may write packages
// and hands chart-mirror.sh the GHCR namespace of the repository's owner and the run's token.
func TestChartMirrorWorkflowFillsGHCRWithTheRunToken(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), ".github/workflows/chart-mirror.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Run string            `yaml:"run"`
				Env map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatal(err)
	}
	job, ok := wf.Jobs["mirror"]
	if !ok {
		t.Fatal("chart-mirror.yml has no mirror job")
	}
	if strings.Contains(job.If, "FORGE_HOST") {
		t.Errorf("the mirror job still waits for FORGE_HOST: if %q", job.If)
	}
	if job.Permissions["packages"] != "write" {
		t.Errorf("the mirror job cannot write packages: permissions %v", job.Permissions)
	}
	var push map[string]string
	for _, s := range job.Steps {
		if strings.Contains(s.Run, "chart-mirror.sh push") {
			push = s.Env
		}
	}
	if push == nil {
		t.Fatal("no step runs chart-mirror.sh push")
	}
	want := map[string]string{
		"CHART_MIRROR_USERNAME": "${{ github.actor }}",
		"CHART_MIRROR_TOKEN":    "${{ secrets.GITHUB_TOKEN }}",
	}
	for k, v := range want {
		if push[k] != v {
			t.Errorf("push step env %s = %q, want %q", k, push[k], v)
		}
	}
	if !strings.HasPrefix(push["CHART_MIRROR"], "ghcr.io/") {
		t.Errorf("push step env CHART_MIRROR = %q, want a ghcr.io namespace", push["CHART_MIRROR"])
	}
}

// On the staging host helm logs in to the mirror with the credential the host keeps for
// GHCR (ghcr-pull.json), the password on stdin (#475).
func TestChartMirrorLoginUsesTheGHCRCredential(t *testing.T) {
	bin := t.TempDir()
	calls := filepath.Join(bin, "helm.calls")
	stdin := filepath.Join(bin, "helm.stdin")
	if err := os.WriteFile(filepath.Join(bin, "helm"), []byte("#!/bin/sh\necho \"$*\" >>\""+calls+"\"\ncat >\""+stdin+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cred := filepath.Join(bin, "ghcr-pull.json")
	if err := os.WriteFile(cred, []byte(`{"username": "puller", "password": "pull-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "infra/staging/chart-mirror.sh", "login")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "GHCR_PULL_FILE="+cred)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chart-mirror.sh login: %v\n%s", err, out)
	}
	got, _ := os.ReadFile(calls)
	if !strings.Contains(string(got), "registry login ghcr.io -u puller --password-stdin") {
		t.Errorf("helm did not log in to ghcr.io as the GHCR puller:\n%s", got)
	}
	if strings.Contains(string(got), "pull-secret") || strings.Contains(string(out), "pull-secret") {
		t.Error("the password reached a command line or the log")
	}
	if pw, _ := os.ReadFile(stdin); strings.TrimSpace(string(pw)) != "pull-secret" {
		t.Errorf("helm read %q on stdin, want the GHCR password", pw)
	}
}
