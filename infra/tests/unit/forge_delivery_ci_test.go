// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors
//
// One repository variable, FORGE_HOST, moves image delivery off GitHub.
//
// GitHub stays the official home of the workflows. When Actions is unavailable there, the
// same files run on the company forge (a Gitea instance with its own runner and container
// registry). FORGE_HOST is the switch: unset, build-publish.yml behaves exactly as before
// (GHCR, keyless cosign, GitHub attestations); set to the forge host, it pushes to that
// host's registry, reads the private Go modules from it and leaves out the steps that need
// GitHub's OIDC issuer.
//
// Like ecr_publish_ci_test.go, there is deliberately no skip here.

package unit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type forgeStep struct {
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
	With map[string]string `yaml:"with"`
}

func buildPublishSteps(t *testing.T) []forgeStep {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(), buildPublishWorkflow))
	if err != nil {
		t.Fatalf("%s: cannot read the workflow this test guards: %v", buildPublishWorkflow, err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []forgeStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("%s is not valid YAML: %v", buildPublishWorkflow, err)
	}
	job, ok := wf.Jobs["build-publish"]
	if !ok {
		t.Fatalf("%s: no `build-publish` job", buildPublishWorkflow)
	}
	return job.Steps
}

func stepByID(t *testing.T, steps []forgeStep, id string) forgeStep {
	t.Helper()
	for _, s := range steps {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("%s: no step with id %q", buildPublishWorkflow, id)
	return forgeStep{}
}

// resolveRegistry runs the script of the `resolve-registry` step the way the runner does
// and returns the outputs it wrote.
func resolveRegistry(t *testing.T, env map[string]string) map[string]string {
	t.Helper()
	step := stepByID(t, buildPublishSteps(t), "resolve-registry")
	out := filepath.Join(t.TempDir(), "github_output")
	cmd := exec.Command("bash", "-c", step.Run)
	cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+out)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("resolve-registry script failed: %v\n%s", err, combined)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("resolve-registry wrote no outputs: %v", err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = v
		}
	}
	return got
}

// The step reads the switch from the repository variable, so a caller does not have to
// pass anything for the forge to take effect.
func TestResolveRegistryReadsTheForgeHostVariable(t *testing.T) {
	step := stepByID(t, buildPublishSteps(t), "resolve-registry")
	if got, want := step.Env["FORGE_HOST"], "${{ vars.FORGE_HOST }}"; got != want {
		t.Errorf("%s: resolve-registry env FORGE_HOST = %q, want %q", buildPublishWorkflow, got, want)
	}
}

// SBOM and provenance follow `sign` on GitHub and are off on the forge, as plain text
// buildx accepts. A manual run from a branch other than develop is tagged with the branch
// and the short SHA under either name the two runners give that event.
func TestResolveRegistryDecidesAttestationsAndAdhocTags(t *testing.T) {
	base := map[string]string{"EXPLICIT": "", "OWNER": "getloopscale"}
	cases := []struct {
		name                    string
		forge, sign, event, ref string
		sbom, provenance, adhoc string
	}{
		{"signed release on GitHub", "", "true", "push", "refs/tags/v1.2.3", "true", "mode=max", "false"},
		{"develop on GitHub", "", "false", "push", "refs/heads/develop", "false", "false", "false"},
		{"manual run on GitHub", "", "false", "workflow_dispatch", "refs/heads/workspace", "false", "false", "true"},
		{"manual run on the forge", "git.example.com", "false", "workflow_call", "refs/heads/workspace", "false", "false", "true"},
		{"develop on the forge", "git.example.com", "false", "workflow_call", "refs/heads/develop", "false", "false", "false"},
		{"release tag on the forge asks for signing and gets none", "git.example.com", "true", "workflow_call", "refs/tags/v1.2.3", "false", "false", "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"FORGE_HOST": tc.forge, "SIGN": tc.sign, "EVENT_NAME": tc.event, "REF": tc.ref}
			for k, v := range base {
				env[k] = v
			}
			got := resolveRegistry(t, env)
			for k, want := range map[string]string{"sbom": tc.sbom, "provenance": tc.provenance, "adhoc": tc.adhoc} {
				if got[k] != want {
					t.Errorf("output %s = %q, want %q", k, got[k], want)
				}
			}
		})
	}
}

// The push step takes those two decisions from the script, and the tag rules for a manual
// run take `adhoc`; none of them evaluates `inputs.sign` or `github.event_name` itself.
func TestPushStepUsesTheDecisionsOfTheScript(t *testing.T) {
	push := stepByID(t, buildPublishSteps(t), "build")
	for input, want := range map[string]string{
		"sbom":       "${{ steps.resolve-registry.outputs.sbom }}",
		"provenance": "${{ steps.resolve-registry.outputs.provenance }}",
	} {
		if push.With[input] != want {
			t.Errorf("%s: build.with.%s = %q, want %q", buildPublishWorkflow, input, push.With[input], want)
		}
	}
	meta := stepByID(t, buildPublishSteps(t), "meta")
	const adhoc = "enable=${{ steps.resolve-registry.outputs.adhoc == 'true' }}"
	if got := strings.Count(meta.With["tags"], adhoc); got != 2 {
		t.Errorf("%s: %d tag rules are enabled by `adhoc`, want 2 (branch and short SHA)", buildPublishWorkflow, got)
	}
	if strings.Contains(meta.With["tags"], "github.event_name") {
		t.Errorf("%s: a tag rule still reads github.event_name, which differs between GitHub and the forge inside a reusable workflow", buildPublishWorkflow)
	}
}

func TestResolveRegistryOutputs(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want map[string]string
	}{
		{
			name: "without the variable the image goes to GHCR with keyless signing available",
			env:  map[string]string{"EXPLICIT": "", "FORGE_HOST": "", "OWNER": "GetLoopScale"},
			want: map[string]string{
				"registry": "ghcr.io/getloopscale", "host": "ghcr.io",
				"keyless": "true", "gomod_git_host": "github.com",
			},
		},
		{
			name: "with the variable the image goes to the forge and keyless signing is off",
			env:  map[string]string{"EXPLICIT": "", "FORGE_HOST": "git.example.com", "OWNER": "GetLoopScale"},
			want: map[string]string{
				"registry": "git.example.com/getloopscale", "host": "git.example.com",
				"keyless": "false", "gomod_git_host": "git.example.com",
			},
		},
		{
			name: "an explicit registry input still wins over both",
			env:  map[string]string{"EXPLICIT": "registry.example.org/team", "FORGE_HOST": "", "OWNER": "getloopscale"},
			want: map[string]string{
				"registry": "registry.example.org/team", "host": "registry.example.org",
				"keyless": "true", "gomod_git_host": "github.com",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRegistry(t, tc.env)
			for k, want := range tc.want {
				if got[k] != want {
					t.Errorf("output %s = %q, want %q", k, got[k], want)
				}
			}
		})
	}
}

// The login goes to whichever registry was resolved. A literal `ghcr.io` here is what kept
// the workflow from publishing anywhere else.
func TestRegistryLoginFollowsTheResolvedRegistry(t *testing.T) {
	const want = "${{ steps.resolve-registry.outputs.host }}"
	for _, s := range buildPublishSteps(t) {
		if s.With["registry"] == want && strings.HasPrefix(s.Uses, "docker/login-action@") {
			return
		}
	}
	t.Errorf("%s: no docker/login-action step logs in to %s", buildPublishWorkflow, want)
}

// Keyless cosign and GitHub attestations ask GitHub's OIDC issuer for a token. On the
// forge there is no such issuer, so each of those steps must be conditioned on `keyless`.
func TestKeylessStepsAreSkippedOnTheForge(t *testing.T) {
	const guard = "steps.resolve-registry.outputs.keyless == 'true'"
	checked := 0
	for _, s := range buildPublishSteps(t) {
		keyless := strings.HasPrefix(s.Uses, "actions/attest-build-provenance@") ||
			strings.HasPrefix(s.Uses, "sigstore/cosign-installer@") ||
			strings.Contains(s.Run, "cosign sign") || strings.Contains(s.Run, "cosign verify")
		if !keyless {
			continue
		}
		checked++
		if !strings.Contains(s.If, guard) {
			t.Errorf("%s: step %q runs without the keyless guard (if: %q)", buildPublishWorkflow, s.Name, s.If)
		}
	}
	if checked < 4 {
		t.Fatalf("%s: found %d keyless steps, expected at least 4; the detection in this test no longer matches the workflow", buildPublishWorkflow, checked)
	}
}

// Both builds hand the Dockerfile the host that serves the private Go modules.
func TestBuildsPassTheGoModuleHost(t *testing.T) {
	const want = "GOMOD_GIT_HOST=${{ steps.resolve-registry.outputs.gomod_git_host }}"
	builds := 0
	for _, s := range buildPublishSteps(t) {
		if !strings.HasPrefix(s.Uses, "docker/build-push-action@") {
			continue
		}
		builds++
		if !strings.Contains(s.With["build-args"], want) {
			t.Errorf("%s: step %q does not pass %s", buildPublishWorkflow, s.Name, want)
		}
	}
	if builds != 2 {
		t.Fatalf("%s: found %d docker/build-push-action steps, expected 2 (scan and push)", buildPublishWorkflow, builds)
	}
}

// Every Dockerfile that downloads the private modules with a token takes the host as a
// build argument, defaulting to github.com.
func TestPrivateModuleDockerfilesTakeTheGitHost(t *testing.T) {
	for _, rel := range []string{
		"api/Dockerfile",
		"operators/Dockerfile.app-operator",
		"operators/Dockerfile.tenant-operator",
		"operators/Dockerfile.preview-operator",
		"operators/Dockerfile.platform-operator",
		"operators/Dockerfile.registry-token-minter",
		"operators/Dockerfile.cell-operator",
	} {
		data, err := os.ReadFile(filepath.Join(repoRoot(), rel))
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		text := string(data)
		if !strings.Contains(text, "ARG GOMOD_GIT_HOST=github.com") {
			t.Errorf("%s: does not declare `ARG GOMOD_GIT_HOST=github.com`", rel)
		}
		if !strings.Contains(text, "@${GOMOD_GIT_HOST}/getloopscale/") {
			t.Errorf("%s: the token rewrite does not use ${GOMOD_GIT_HOST}", rel)
		}
		if strings.Contains(text, "@github.com/getloopscale/") {
			t.Errorf("%s: the token rewrite still names github.com in text", rel)
		}
	}
}

// The caller in this repository hands over the forge credentials; a reusable workflow
// does not inherit secrets.
func TestReleaseArtifactsPassesTheForgeCredentials(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), releaseArtifactsWorkflow))
	if err != nil {
		t.Fatalf("%s: %v", releaseArtifactsWorkflow, err)
	}
	for _, want := range []string{
		"FORGE_USERNAME: ${{ secrets.FORGE_USERNAME }}",
		"FORGE_TOKEN: ${{ secrets.FORGE_TOKEN }}",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("%s: the images job does not pass %q", releaseArtifactsWorkflow, want)
		}
	}
}

// The Helm charts follow the images: GHCR by default, the forge registry when FORGE_HOST is
// set. A red `charts` job fails the whole `artifacts` run, and staging does not deploy a
// commit whose `artifacts` run failed.
func TestChartsFollowTheForgeHost(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), releaseArtifactsWorkflow))
	if err != nil {
		t.Fatalf("%s: %v", releaseArtifactsWorkflow, err)
	}
	text := string(data)
	for _, want := range []string{
		"REGISTRY_HOST: ${{ vars.FORGE_HOST || 'ghcr.io' }}",
		`helm registry login "${REGISTRY_HOST}"`,
		`"oci://${REGISTRY_HOST}/${NS}/charts"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s: the charts job lacks %q", releaseArtifactsWorkflow, want)
		}
	}
	for _, banned := range []string{"helm registry login ghcr.io", `"oci://ghcr.io/`} {
		if strings.Contains(text, banned) {
			t.Errorf("%s: the charts job still names GHCR in text: %q", releaseArtifactsWorkflow, banned)
		}
	}
}

// On the forge, loop-mem's image job received `trivy: true`, skipped both Trivy steps and
// pushed an image with a CRITICAL finding (#289). The switch is decided as text by the
// script, the steps compare that text, and a guard refuses to push when the gate was asked
// for and the scan did not pass.
func TestTheTrivyGateCannotBeSkippedSilently(t *testing.T) {
	base := map[string]string{"EXPLICIT": "", "OWNER": "getloopscale", "FORGE_HOST": "git.example.com", "SIGN": "false", "EVENT_NAME": "workflow_call", "REF": "refs/heads/develop"}
	for trivy, want := range map[string]string{"true": "true", "false": "false", "": "false"} {
		env := map[string]string{"TRIVY": trivy}
		for k, v := range base {
			env[k] = v
		}
		if got := resolveRegistry(t, env)["trivy"]; got != want {
			t.Errorf("TRIVY=%q: output trivy = %q, want %q", trivy, got, want)
		}
	}

	steps := buildPublishSteps(t)
	if got := stepByID(t, steps, "resolve-registry").Env["TRIVY"]; got != "${{ inputs.trivy }}" {
		t.Errorf("resolve-registry env TRIVY = %q, want ${{ inputs.trivy }}", got)
	}
	const decided = "${{ steps.resolve-registry.outputs.trivy == 'true' }}"
	for _, id := range []string{"trivy-build", "trivy-scan"} {
		if got := stepByID(t, steps, id).If; got != decided {
			t.Errorf("step %s: if = %q, want %q", id, got, decided)
		}
	}
	guard, build := -1, -1
	for i, s := range steps {
		switch s.ID {
		case "trivy-guard":
			guard = i
		case "build":
			build = i
		}
	}
	if guard < 0 || build < 0 || guard > build {
		t.Fatalf("no trivy-guard step before the push (guard at %d, build at %d)", guard, build)
	}
	g := steps[guard]
	if want := "${{ steps.resolve-registry.outputs.trivy == 'true' && steps.trivy-scan.outcome != 'success' }}"; g.If != want {
		t.Errorf("trivy-guard: if = %q, want %q", g.If, want)
	}
	if !strings.Contains(g.Run, "exit 1") {
		t.Errorf("trivy-guard does not fail the job:\n%s", g.Run)
	}
}

// The company forge hands every boolean input of a reusable workflow over as false: the
// literal `true`, `${{ true }}` and a `default: true` alike (forge runs 485 and 486,
// 2026-12-01). String inputs arrive intact. With `trivy` a boolean, the Trivy gate never ran
// on the forge and every image went out unscanned (#289). The switches are strings, and a
// condition on one compares it to 'true': a bare `inputs.sign` is true for "false" too.
func TestTheReusableSwitchesAreStringsTheForgeDelivers(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), buildPublishWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		On struct {
			WorkflowCall struct {
				Inputs map[string]struct {
					Type    string `yaml:"type"`
					Default any    `yaml:"default"`
				} `yaml:"inputs"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatal(err)
	}
	for name, in := range wf.On.WorkflowCall.Inputs {
		if in.Type == "boolean" {
			t.Errorf("input %s is a boolean, which the forge delivers as false whatever the caller passes", name)
		}
	}
	for _, name := range []string{"sign", "verify", "trivy"} {
		in, ok := wf.On.WorkflowCall.Inputs[name]
		if !ok || in.Type != "string" || in.Default != "false" {
			t.Errorf("input %s = %+v, want a string defaulting to \"false\"", name, in)
		}
	}
	bare := regexp.MustCompile(`inputs\.(sign|verify|trivy)\b(\s*[^=\s]|\s*$)`)
	for _, s := range buildPublishSteps(t) {
		if bare.MatchString(s.If) {
			t.Errorf("step %q: `if: %s` reads a switch without comparing it to 'true'", s.Name, s.If)
		}
	}

	caller, err := os.ReadFile(filepath.Join(repoRoot(), releaseArtifactsWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"trivy: ${{ 'true' }}", `sign: ${{ needs.plan.outputs.sign }}`} {
		if !strings.Contains(string(caller), want) {
			t.Errorf("%s does not pass %s", releaseArtifactsWorkflow, want)
		}
	}
}

// On the forge, trivy-action's own setup clones its install script from GitHub and fails
// (git exits 128, forge run 492), so the gate failed every image. There the binary is
// installed by a step of its own, from the release, checked against its checksum, the way
// loop-sandbox's supply-chain workflow does it (loop-sandbox #34).
func TestTheForgeInstallsTrivyWithoutTheActionsSetup(t *testing.T) {
	steps := buildPublishSteps(t)
	install, scan := -1, -1
	for i, s := range steps {
		switch s.ID {
		case "trivy-install":
			install = i
		case "trivy-scan":
			scan = i
		}
	}
	if install < 0 || scan < 0 || install > scan {
		t.Fatalf("no trivy-install step before trivy-scan (install at %d, scan at %d)", install, scan)
	}
	in := steps[install]
	if want := "${{ steps.resolve-registry.outputs.trivy == 'true' && vars.FORGE_HOST != '' }}"; in.If != want {
		t.Errorf("trivy-install: if = %q, want %q", in.If, want)
	}
	// --retry: GitHub answered 500 to one download of the release (forge run 504, job 1390)
	// and the image did not ship.
	for _, want := range []string{"sha256sum --check --strict", `"${GITHUB_PATH}"`, "TRIVY_VERSION", "TRIVY_SHA256", "--retry 5"} {
		if !strings.Contains(in.Run+fmt.Sprint(in.Env), want) {
			t.Errorf("trivy-install lacks %q", want)
		}
	}
	if got := steps[scan].With["skip-setup-trivy"]; got != "${{ vars.FORGE_HOST != '' }}" {
		t.Errorf("trivy-scan: skip-setup-trivy = %q, want ${{ vars.FORGE_HOST != '' }}", got)
	}
}
