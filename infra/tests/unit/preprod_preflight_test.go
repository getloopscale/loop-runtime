// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// What `helmfile build` prints for every helmfile here: a remote chart, a chart from an OCI
// repository, a chart the environment leaves out, and a local chart whose dependency comes
// from a repository of its own.
const preflightHelmfileState = `repositories:
- name: grafana
  url: https://grafana.example/helm-charts
- name: jetstack
  url: https://jetstack.example
- name: agentgateway
  url: cr.agentgateway.example/charts
  oci: true
releases:
- name: promtail
  chart: grafana/promtail
  version: 6.16.6
- name: cert-manager
  chart: jetstack/cert-manager
  version: v1.14.5
- name: agentgateway
  chart: agentgateway/agentgateway
  version: v1.5.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
- name: minio
  chart: jetstack/not-installed
  version: 1.0.0
  installed: false
- name: velero
  chart: ../helm/velero
`

const preflightLocalChart = `apiVersion: v2
name: velero
version: 1.0.0
dependencies:
- name: velero
  version: 7.2.1
  repository: https://vmware.example/helm-charts
- name: library
  version: 0.1.0
  repository: file://../library
`

// preprodPreflight runs infra/preprod/preflight.sh with stand-ins for aws, kubectl, curl, helm
// and helmfile; every call they get is written to the returned list.
func preprodPreflight(t *testing.T, phase string, env ...string) (calls []string, output string, err error) {
	t.Helper()
	if _, err := exec.LookPath("yq"); err != nil {
		t.Fatalf("yq (mikefarah's v4) is required, as on the preprod runner: %v", err)
	}
	root, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	write := func(path, body string, mode os.FileMode) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	script, readErr := os.ReadFile(filepath.Join(repoRoot(), "infra", "preprod", "preflight.sh"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	write("infra/preprod/preflight.sh", string(script), 0o755)
	for _, file := range []string{"infra/staging/chart-mirror.sh", "infra/helmfile/environments/preprod.yaml", "infra/tools/cluster-version-check.sh", "infra/kubernetes/version.conf"} {
		body, err := os.ReadFile(filepath.Join(repoRoot(), file))
		if err != nil {
			t.Fatal(err)
		}
		write(file, string(body), 0o755)
	}
	write("infra/helm/velero/Chart.yaml", preflightLocalChart, 0o644)
	for _, file := range []string{"core", "build", "cell", "secrets"} {
		write("infra/helmfile/"+file+".helmfile.yaml.gotmpl", "", 0o644)
	}
	write("state.yaml", preflightHelmfileState, 0o644)
	stub := func(name, body string) {
		write("bin/"+name, "#!/usr/bin/env bash\necho \""+name+" $*\" >> \"$CALLS\"\n"+body, 0o755)
	}
	stub("aws", `case "$*" in
  "ecr get-login-password"*) [[ -z "${NO_ECR_LOGIN:-}" ]] || { echo "AccessDeniedException: ecr:GetAuthorizationToken" >&2; exit 254; }; echo ecr-token ;;
  "sts get-caller-identity"*) [[ -z "${BAD_CREDENTIALS:-}" ]] || { echo "Unable to locate credentials" >&2; exit 253; }; echo arn:aws:sts::1:assumed-role/preprod-apply/run ;;
esac
`)
	// Every cluster answers on the minor of infra/kubernetes/version.conf, but the one named by
	// OLD_MINOR, which answers on 1.34.
	stub("kubectl", `[[ "$*" != "--context ${SILENT:-none} "* ]] || exit 1
if [[ "$3" == version ]]; then
  . "$(dirname "$0")/../infra/kubernetes/version.conf"
  minor=${KUBERNETES_MINOR#1.}
  [[ "$2" != "${OLD_MINOR:-none}" ]] || minor=34
  echo '{"serverVersion":{"major":"1","minor":"'"$minor"'"}}'
fi
`)
	stub("curl", `[[ -z "${CRD_DOWN:-}" || "$*" != *"$CRD_DOWN"* ]]
`)
	stub("helm", `[[ "$1 $2" == "registry login" ]] && { cat >/dev/null; exit 0; }
if [[ -n "${DOWN_REPO:-}" && "$*" == *"$DOWN_REPO"* ]]; then
  echo "Error: looks like \"$DOWN_REPO\" is not a valid chart repository or cannot be reached" >&2
  exit 1
fi
`)
	// trivy finds a fixable CRITICAL or HIGH in the image named by VULNERABLE, and exits with the
	// code it was told to use for findings.
	stub("trivy", `code=1; args=("$@")
for i in "${!args[@]}"; do [[ "${args[$i]}" == --exit-code ]] && code="${args[$((i + 1))]}"; done
[[ -n "${VULNERABLE:-}" && "$*" == *"/$VULNERABLE:"* ]] && { echo "Total: 1 (HIGH: 1, CRITICAL: 0)"; echo "golang.org/x/net CVE-2026-0001 HIGH fixed 0.64.0"; exit "$code"; }
[[ -n "${UNREADABLE:-}" && "$*" == *"/$UNREADABLE:"* ]] && { echo "FATAL unable to find the specified image" >&2; exit 1; }
exit 0
`)
	stub("helmfile", `[[ "$*" == *" build" ]] || exit 1
cat "$(dirname "$0")/../state.yaml"
[[ -z "${UNDECLARED_CHART:-}" ]] || printf -- '- name: extra\n  chart: %s\n  version: 1.0.0\n' "$UNDECLARED_CHART"
`)
	cmd := exec.Command("bash", filepath.Join(root, "infra", "preprod", "preflight.sh"), phase)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"), "CALLS="+log,
		"PREFLIGHT_PAUSE_SECONDS=0", "MONITORING_CRDS=https://crds.example/a.yaml https://crds.example/b.yaml")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if b, readErr := os.ReadFile(log); readErr == nil {
		calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	return calls, string(out), err
}

// A chart repository that does not answer fails the preflight, which names the repository and
// the chart. On 2026-12-16 one did so inside the core sync, after the install had changed the
// clusters (#644).
func TestPreprodPreflightNamesAnUnreachableChartRepository(t *testing.T) {
	calls, out, err := preprodPreflight(t, "platform", "DOWN_REPO=https://grafana.example/helm-charts")
	if err == nil {
		t.Fatalf("the preflight passed with a chart repository down:\n%s", out)
	}
	if !strings.Contains(out, "promtail 6.16.6 from repository grafana (https://grafana.example/helm-charts)") {
		t.Errorf("the failure must name the chart and its repository, got:\n%s", out)
	}
	for _, call := range calls {
		if strings.HasPrefix(call, "helmfile ") && !strings.HasSuffix(call, " build") {
			t.Errorf("the preflight must only render the helmfiles, it ran %q", call)
		}
	}
}

// Every chart the phase installs is downloaded, from where the sync takes it: the remote
// charts by version, the OCI ones by oci://, by the digest a release pins when it pins one
// (#664), and the remote dependencies of the local charts.
func TestPreprodPreflightDownloadsEveryChartTheInstallUses(t *testing.T) {
	calls, out, err := preprodPreflight(t, "platform")
	if err != nil {
		t.Fatalf("preflight.sh: %v\n%s", err, out)
	}
	var pulls []string
	for _, call := range calls {
		if strings.HasPrefix(call, "helm pull ") {
			fields := strings.Fields(call)
			pulls = append(pulls, strings.Join(slices.DeleteFunc(fields, func(f string) bool {
				return strings.Contains(f, string(filepath.Separator)+"tmp") || strings.HasPrefix(f, "/")
			}), " "))
		}
	}
	for _, want := range []string{
		"helm pull promtail --repo https://grafana.example/helm-charts -d --version 6.16.6",
		"helm pull cert-manager --repo https://jetstack.example -d --version v1.14.5",
		"helm pull oci://cr.agentgateway.example/charts/agentgateway@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa -d",
		"helm pull velero --repo https://vmware.example/helm-charts -d --version 7.2.1",
	} {
		if !slices.Contains(pulls, want) {
			t.Errorf("no %q among the downloads:\n  %s", want, strings.Join(pulls, "\n  "))
		}
	}
	for _, pull := range pulls {
		if strings.Contains(pull, "not-installed") || strings.Contains(pull, "library") {
			t.Errorf("downloaded a chart the install does not fetch: %q", pull)
		}
	}
	// The five helmfiles render the same charts here; each is downloaded once.
	if len(pulls) != 4 {
		t.Errorf("%d downloads, want 4:\n  %s", len(pulls), strings.Join(pulls, "\n  "))
	}
}

// Credentials, a cluster API and a CRD download that fail are all named in one run, so one
// preflight shows everything to fix.
func TestPreprodPreflightNamesEveryProblemAtOnce(t *testing.T) {
	_, out, err := preprodPreflight(t, "platform", "BAD_CREDENTIALS=1", "SILENT=cell-1", "CRD_DOWN=b.yaml")
	if err == nil {
		t.Fatalf("the preflight passed:\n%s", out)
	}
	for _, says := range []string{"AWS credentials do not work", "cluster cell-1: its API does not answer", "CRD https://crds.example/b.yaml"} {
		if !strings.Contains(out, says) {
			t.Errorf("the output does not say %q:\n%s", says, out)
		}
	}
}

// A cluster infra-live made on another minor than infra/kubernetes/version.conf fails the
// preflight before the install changes anything, and the failure names the cluster.
func TestPreprodPreflightRefusesAClusterOnAnotherKubernetesMinor(t *testing.T) {
	_, out, err := preprodPreflight(t, "platform", "OLD_MINOR=cell-0")
	if err == nil {
		t.Fatalf("the preflight passed with cell-0 on 1.34:\n%s", out)
	}
	if !strings.Contains(out, "cluster cell-0 runs Kubernetes 1.34") {
		t.Errorf("the failure does not name the cluster and its minor:\n%s", out)
	}
}

// The openbao phase touches the secrets cluster alone.
func TestPreprodPreflightOfOpenBaoAsksOnlyTheSecretsCluster(t *testing.T) {
	calls, out, err := preprodPreflight(t, "openbao")
	if err != nil {
		t.Fatalf("preflight.sh openbao: %v\n%s", err, out)
	}
	for _, call := range calls {
		if strings.HasPrefix(call, "kubectl --context ") && !strings.HasPrefix(call, "kubectl --context secrets ") {
			t.Errorf("asked another cluster: %q", call)
		}
	}
}

// Pre-prod's charts come from the ECR mirror (#644), which needs a login: the preflight logs
// helm in before its first download, and names a login that fails.
func TestPreprodPreflightLogsInToTheChartMirrorBeforeItDownloads(t *testing.T) {
	calls, out, err := preprodPreflight(t, "platform")
	if err != nil {
		t.Fatalf("preflight.sh: %v\n%s", err, out)
	}
	login, firstPull := -1, -1
	for i, call := range calls {
		if strings.HasPrefix(call, "helm registry login 697741969364.dkr.ecr.us-east-1.amazonaws.com -u AWS --password-stdin") && login < 0 {
			login = i
		}
		if strings.HasPrefix(call, "helm pull ") && firstPull < 0 {
			firstPull = i
		}
	}
	if login < 0 || firstPull < 0 || login > firstPull {
		t.Errorf("helm must log in to the ECR mirror before the first download (login at %d, first pull at %d):\n  %s", login, firstPull, strings.Join(calls, "\n  "))
	}
	_, out, err = preprodPreflight(t, "platform", "NO_ECR_LOGIN=1")
	if err == nil || !strings.Contains(out, "chart mirror") {
		t.Errorf("a failed mirror login must fail the preflight and name the mirror, got err %v:\n%s", err, out)
	}
}

// The last barrier before AWS: every image preprod pins is scanned with the policy the publish
// gate uses (build-publish.yml's Trivy step), so an image built before a CVE fix is refused
// before the install changes anything.
func TestPreprodPreflightScansEveryPinnedImageWithThePublishPolicy(t *testing.T) {
	var gate struct {
		Jobs map[string]struct {
			Steps []struct {
				ID   string         `yaml:"id"`
				With map[string]any `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".github", "workflows", "build-publish.yml")), &gate); err != nil {
		t.Fatal(err)
	}
	var severity string
	var ignoreUnfixed bool
	for _, job := range gate.Jobs {
		for _, step := range job.Steps {
			if step.ID == "trivy-scan" {
				severity, _ = step.With["severity"].(string)
				ignoreUnfixed = step.With["ignore-unfixed"] == true
			}
		}
	}
	if severity == "" || !ignoreUnfixed {
		t.Fatalf("build-publish.yml's trivy-scan step: severity %q, ignore-unfixed %v", severity, ignoreUnfixed)
	}
	var env struct {
		PlatformImages struct {
			Registry string            `yaml:"registry"`
			Tags     map[string]string `yaml:"tags"`
		} `yaml:"platformImages"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helmfile", "environments", "preprod.yaml")), &env); err != nil {
		t.Fatal(err)
	}
	calls, out, err := preprodPreflight(t, "platform")
	if err != nil {
		t.Fatalf("preflight.sh: %v\n%s", err, out)
	}
	for image, tag := range env.PlatformImages.Tags {
		ref := env.PlatformImages.Registry + image + ":" + tag
		found := false
		for _, call := range calls {
			if strings.HasPrefix(call, "trivy image ") && strings.HasSuffix(call, " "+ref) {
				found = true
				if !strings.Contains(call, "--severity "+severity) || !strings.Contains(call, "--ignore-unfixed") {
					t.Errorf("%s is scanned with another policy than the publish gate's (%s, fixed only): %s", image, severity, call)
				}
			}
		}
		if !found {
			t.Errorf("%s is not scanned", ref)
		}
	}
	calls, out, err = preprodPreflight(t, "openbao")
	if err != nil {
		t.Fatalf("preflight.sh openbao: %v\n%s", err, out)
	}
	for _, call := range calls {
		if strings.HasPrefix(call, "trivy image ") && !strings.Contains(call, "--download-db-only") {
			t.Errorf("the openbao phase installs no platform image, yet scanned one: %s", call)
		}
	}
}

func TestPreprodPreflightRefusesAnImageWithAFixableCriticalOrHighCVE(t *testing.T) {
	_, out, err := preprodPreflight(t, "platform", "VULNERABLE=loopruntime-api", "UNREADABLE=loopedge")
	if err == nil {
		t.Fatalf("the preflight passed an image with a fixable HIGH CVE:\n%s", out)
	}
	for _, says := range []string{"loopruntime-api", "CVE-2026-0001", "loopedge", "cannot be scanned"} {
		if !strings.Contains(out, says) {
			t.Errorf("the output does not say %q:\n%s", says, out)
		}
	}
}

// A release whose chart names a repository the helmfile does not declare fails the sync with
// "repo <name> not found", as the loopsandbox release did in the preprod cell-0 sync on
// 2026-12-18 after the preflight had passed. The preflight names it instead of leaving the chart
// out of its check.
func TestPreprodPreflightNamesAChartWhoseRepositoryIsNotDeclared(t *testing.T) {
	_, out, err := preprodPreflight(t, "platform", "UNDECLARED_CHART=loopsandbox/loopsandbox")
	if err == nil {
		t.Fatalf("the preflight passed with a release whose repository is not declared:\n%s", out)
	}
	if !strings.Contains(out, "release extra reads chart loopsandbox/loopsandbox from repository loopsandbox, which the core helmfile does not declare") {
		t.Errorf("the preflight does not name the undeclared repository:\n%s", out)
	}
}
