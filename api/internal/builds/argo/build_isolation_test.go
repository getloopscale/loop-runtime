// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package argo

import (
	"fmt"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// Isolation of the build (#1376). A tenant's code runs in the steps that install, build, scan and
// image its source. Those pods run on nodes of their own, which nothing of the platform tolerates,
// under a seccomp profile, as a ServiceAccount that holds no token, and with an egress policy of
// their own. The steps that sign hold the platform's signing key, so they never run there.

// renderedTemplates is every template of the Workflow CR the API submits, by name, as the
// Kubernetes API receives it.
func renderedTemplates(t *testing.T, infra InfraParams, spec deploycontracts.WorkflowSpec) (map[string]any, map[string]map[string]any) {
	t.Helper()
	wf, err := NewWorkflowBuilder(infra).Build(spec)
	if err != nil {
		t.Fatalf("Build() error: %v", err)
	}
	wf.Namespace = "argo"
	dict, err := wf.ToDict()
	if err != nil {
		t.Fatalf("ToDict() error: %v", err)
	}
	wfSpec, _ := dict["spec"].(map[string]any)
	templates := map[string]map[string]any{}
	list, _ := wfSpec["templates"].([]any)
	for _, raw := range list {
		tmpl, _ := raw.(map[string]any)
		name, _ := tmpl["name"].(string)
		templates[name] = tmpl
	}
	return wfSpec, templates
}

// podTemplates are the templates that start a pod: a container or a script, not a DAG.
func podTemplates(templates map[string]map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for name, tmpl := range templates {
		if _, ok := tmpl["container"]; ok {
			out[name] = tmpl
		} else if _, ok := tmpl["script"]; ok {
			out[name] = tmpl
		}
	}
	return out
}

func mainContainer(tmpl map[string]any) map[string]any {
	if c, ok := tmpl["container"].(map[string]any); ok {
		return c
	}
	c, _ := tmpl["script"].(map[string]any)
	return c
}

// tenantCodeStep reports whether a template runs the tenant's code: the language steps run its
// scripts and lockfile, and the image step runs its Dockerfile's RUN lines.
func tenantCodeStep(name string) bool {
	for _, prefix := range []string{"validate-workspace", "install-deps", "build-apps", "security-scan", dockerfileStepTemplate, "build-image-"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// signingStep reports whether a template signs the image. The keyless attestation is not one: it
// reads the SBOM from the workspace and holds no key, only the tenant-scoped identity token, and
// it moves off the build pool with the keyless signing work that follows #1376.
func signingStep(name string) bool {
	return strings.HasPrefix(name, "sign-")
}

func toleratesBuildTaint(tmpl map[string]any) bool {
	list, _ := tmpl["tolerations"].([]any)
	for _, raw := range list {
		tol, _ := raw.(map[string]any)
		if tol["key"] == BuildPoolTaintKey || (tol["key"] == nil && tol["operator"] == "Exists") {
			return true
		}
	}
	return false
}

func mountsVolume(tmpl map[string]any, volume string) bool {
	mounts, _ := mainContainer(tmpl)["volumeMounts"].([]any)
	for _, raw := range mounts {
		if m, _ := raw.(map[string]any); m["name"] == volume {
			return true
		}
	}
	return false
}

func readsSecret(tmpl map[string]any, secret string) bool {
	if mountsVolume(tmpl, secret) {
		return true
	}
	env, _ := mainContainer(tmpl)["env"].([]any)
	for _, raw := range env {
		e, _ := raw.(map[string]any)
		if dig(e, "valueFrom", "secretKeyRef", "name") == secret {
			return true
		}
	}
	return false
}

func dig(v any, path ...string) any {
	for _, key := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[key]
	}
	return v
}

// isolationCases are the workflows the rules hold for: one Node app, a monorepo of two apps in
// two languages, and keyless signing with attestation.
func isolationCases() map[string]struct {
	infra InfraParams
	spec  deploycontracts.WorkflowSpec
} {
	mixed := testSpec()
	mixedApps := []deploycontracts.AppSpec{
		{Name: "web", Type: "server", Port: 3000, Runtime: "node", Path: "apps/web"},
		{Name: "worker", Type: "worker", Runtime: "python", Path: "apps/worker"},
	}
	mixed.Apps, mixed.Plan = mixedApps, planFromApps(mixedApps)
	keyless := testInfraParams()
	keyless.CosignKeyless, keyless.CosignAttestEnabled, keyless.Env = true, true, "staging"
	return map[string]struct {
		infra InfraParams
		spec  deploycontracts.WorkflowSpec
	}{
		"one node app":             {testInfraParams(), testSpec()},
		"two languages":            {testInfraParams(), mixed},
		"keyless with attestation": {keyless, testSpec()},
	}
}

func TestTenantCodeStepsRunOnTheBuildPoolOnly(t *testing.T) {
	for name, c := range isolationCases() {
		t.Run(name, func(t *testing.T) {
			_, templates := renderedTemplates(t, c.infra, c.spec)
			seen := 0
			for tmplName, tmpl := range podTemplates(templates) {
				if !tenantCodeStep(tmplName) {
					continue
				}
				seen++
				if !toleratesBuildTaint(tmpl) {
					t.Errorf("%s runs tenant code but does not tolerate the %s taint, so it cannot reach the build pool", tmplName, BuildPoolTaintKey)
				}
				if got := dig(tmpl, "nodeSelector", BuildPoolLabelKey); got != BuildPoolUntrusted {
					t.Errorf("%s runs tenant code with nodeSelector %s=%v, want %s: without it the pod may land on a platform node", tmplName, BuildPoolLabelKey, got, BuildPoolUntrusted)
				}
			}
			if seen < 6 {
				t.Fatalf("found %d tenant-code templates, want at least 6 (validate, install, build, scan, dockerfile, image)", seen)
			}
		})
	}
}

func TestTenantCodeStepsHoldNoServiceAccountToken(t *testing.T) {
	for name, c := range isolationCases() {
		t.Run(name, func(t *testing.T) {
			wfSpec, templates := renderedTemplates(t, c.infra, c.spec)
			if got := wfSpec["automountServiceAccountToken"]; got != false {
				t.Errorf("workflow automountServiceAccountToken = %v, want false: the token of a step's ServiceAccount must not reach its main container", got)
			}
			for tmplName, tmpl := range podTemplates(templates) {
				if !tenantCodeStep(tmplName) {
					continue
				}
				if got := tmpl["serviceAccountName"]; got != untrustedServiceAccountName {
					t.Errorf("%s runs tenant code as ServiceAccount %v, want %s, which has no IAM role and no RBAC", tmplName, got, untrustedServiceAccountName)
				}
				if got := dig(tmpl, "metadata", "labels", BuildTrustLabelKey); got != BuildTrustUntrusted {
					t.Errorf("%s runs tenant code with label %s=%v, want %s: the label selects the tenant-code egress policy", tmplName, BuildTrustLabelKey, got, BuildTrustUntrusted)
				}
				for _, secret := range []string{secretCosignKey, secretMinIOCreds} {
					if readsSecret(tmpl, secret) {
						t.Errorf("%s runs tenant code and reads the Secret %s", tmplName, secret)
					}
				}
				if mountsVolume(tmpl, sigstoreTokenVolumeName) {
					t.Errorf("%s runs tenant code and mounts the signing identity token %s", tmplName, sigstoreTokenVolumeName)
				}
			}
		})
	}
}

func TestTenantCodeStepsRunUnderASeccompProfile(t *testing.T) {
	for name, c := range isolationCases() {
		t.Run(name, func(t *testing.T) {
			_, templates := renderedTemplates(t, c.infra, c.spec)
			for tmplName, tmpl := range podTemplates(templates) {
				if !tenantCodeStep(tmplName) {
					continue
				}
				sc, _ := mainContainer(tmpl)["securityContext"].(map[string]any)
				profile, _ := sc["seccompProfile"].(map[string]any)
				want := map[string]any{"type": "RuntimeDefault"}
				if strings.HasPrefix(tmplName, "build-image-") {
					want = map[string]any{"type": "Localhost", "localhostProfile": BuildKitSeccompProfile}
				}
				if fmt.Sprint(profile) != fmt.Sprint(want) {
					t.Errorf("%s seccompProfile = %v, want %v", tmplName, profile, want)
				}
				annotations, _ := dig(tmpl, "metadata", "annotations").(map[string]any)
				for key, value := range annotations {
					if strings.Contains(key, "apparmor") {
						t.Errorf("%s sets AppArmor annotation %s=%v; the build does not ask to leave the node's AppArmor confinement", tmplName, key, value)
					}
				}
				if !strings.HasPrefix(tmplName, "build-image-") {
					if sc["allowPrivilegeEscalation"] != false {
						t.Errorf("%s allowPrivilegeEscalation = %v, want false", tmplName, sc["allowPrivilegeEscalation"])
					}
					if drop, _ := dig(sc, "capabilities", "drop").([]any); fmt.Sprint(drop) != "[ALL]" {
						t.Errorf("%s drops capabilities %v, want [ALL]", tmplName, drop)
					}
				}
			}
		})
	}
}

func TestSigningStepsNeverRunBesideTenantCode(t *testing.T) {
	for name, c := range isolationCases() {
		t.Run(name, func(t *testing.T) {
			_, templates := renderedTemplates(t, c.infra, c.spec)
			signers := 0
			for tmplName, tmpl := range podTemplates(templates) {
				if readsSecret(tmpl, secretCosignKey) && toleratesBuildTaint(tmpl) {
					t.Errorf("%s reads the signing key Secret %s and tolerates the build taint", tmplName, secretCosignKey)
				}
				if !signingStep(tmplName) {
					continue
				}
				signers++
				if toleratesBuildTaint(tmpl) {
					t.Errorf("%s signs and tolerates the build taint", tmplName)
				}
				if mountsVolume(tmpl, volumeWorkspace) {
					t.Errorf("%s signs and mounts the workspace volume, which pins it to the build node", tmplName)
				}
				terms, _ := dig(tmpl, "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms").([]any)
				offPool := len(terms) > 0
				for _, raw := range terms {
					exprs, _ := dig(raw, "matchExpressions").([]any)
					found := false
					for _, e := range exprs {
						if dig(e, "key") == BuildPoolLabelKey && dig(e, "operator") == "DoesNotExist" {
							found = true
						}
					}
					offPool = offPool && found
				}
				if !offPool {
					t.Errorf("%s has no required node affinity away from %s: affinity %v", tmplName, BuildPoolLabelKey, tmpl["affinity"])
				}
			}
			if signers == 0 {
				t.Fatal("no signing template rendered")
			}
		})
	}
}

// The signature is taken by the digest the image step reported, passed as a parameter, since the
// signing step no longer reads the workspace.
func TestSigningStepSignsTheDigestTheImageStepReported(t *testing.T) {
	wf, err := NewWorkflowBuilder(testInfraParams()).Build(testSpec())
	if err != nil {
		t.Fatalf("Build() error: %v", err)
	}
	main := findDAG(t, wf, entrypointName)
	for _, task := range main.Tasks {
		if task.Name != naming.SignStepName("api") {
			continue
		}
		want := "{{tasks." + naming.BuildImageStepName("api") + ".outputs.parameters.digest}}"
		if got := taskParams(task)[signDigestInput]; got != want {
			t.Errorf("%s passes %s=%q, want %q", task.Name, signDigestInput, got, want)
		}
		return
	}
	t.Fatalf("no %s task in the main DAG", naming.SignStepName("api"))
}

func TestAttestationWithAKeyIsRefused(t *testing.T) {
	infra := testInfraParams()
	infra.CosignAttestEnabled = true
	if _, err := NewWorkflowBuilder(infra).Build(testSpec()); err == nil {
		t.Fatal("Build() accepted attestation with a signing key; the attest step reads the workspace on the build node, so only keyless attestation may run")
	}
}
