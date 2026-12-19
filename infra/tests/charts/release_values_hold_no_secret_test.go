// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Helm keeps the values of every release, and its rendered manifests, in the release's
// own Secret (sh.helm.release.v1.*), for every revision it retains. A secret rendered into
// release values therefore outlives its rotation and is readable by anyone who can read
// that namespace's Secrets. Outside local development the platform's secrets reach the
// pods by reference only: Kubernetes Secrets written by External Secrets, never values.

// secretEnvRead matches a template reading a secret-valued variable of the sync's
// environment.
var secretEnvRead = regexp.MustCompile(`(?:requiredEnv|env)\s+"(LOOP_RUNTIME_[A-Z0-9_]*(?:PASSWORD|SECRET|API_KEY))"`)

// secretReferenceEnv match the pattern and hold no secret: the ARN of a Secrets Manager
// secret, which the aws-secrets-manager release resolves inside the cluster.
var secretReferenceEnv = map[string]bool{
	"LOOP_RUNTIME_DB_MASTER_SECRET":  true,
	"LOOP_RUNTIME_CACHE_AUTH_SECRET": true,
}

// publicDevelopmentSecrets are the development values this repository publishes. They
// are acceptable on a disposable local cluster and nowhere else.
var publicDevelopmentSecrets = []string{
	"loop-runtime-dev-hydra-system-secret!!",
	"loop-runtime-dev-hydra-cookie-secret!!",
	"loop-runtime-dev-cookie-secret-32chars!!",
	"loop-runtime-dev-cipher-secret-32chars!!",
	"cb-loop-runtime-dev-local-only",
	"loop-runtime-dev-callback-secret",
}

// nonLocalEnvironments are the environments whose clusters outlive a developer's session.
var nonLocalEnvironments = []string{"preprod", "prod", "staging"}

// secretValuedEnvNames returns every secret-valued variable a helmfile or a values
// template reads, failing when there is none, which would make the test vacuous.
func secretValuedEnvNames(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, dir := range []string{"infra/helmfile", "infra/helm"} {
		err := filepath.WalkDir(filepath.Join(repoRoot(t), dir), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".gotmpl") {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range secretEnvRead.FindAllStringSubmatch(string(b), -1) {
				if !secretReferenceEnv[m[1]] {
					seen[m[1]] = true
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s: %v", dir, err)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no template reads a secret-valued LOOP_RUNTIME_ variable; the scan pattern is wrong")
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sentinelFor(name string) string { return "sentinel-" + strings.ToLower(name) }

// syncedHelmfiles are the helmfiles a non-local environment syncs: the platform ones and
// the secrets plane.
var syncedHelmfiles = append(append([]string{}, platformHelmfiles...), "secrets.helmfile.yaml.gotmpl")

// allReleaseValues returns the values Helmfile hands to every release of one helmfile
// and environment, keyed by namespace/name. write-values needs no network.
func allReleaseValues(t *testing.T, helmfile, env string, extraEnv []string) map[string]any {
	t.Helper()
	return allReleaseValuesWith(t, extraEnv, "-f", "infra/helmfile/"+helmfile, "-e", env)
}

// allReleaseValuesWith is allReleaseValues for any helmfile arguments, selectors included.
func allReleaseValuesWith(t *testing.T, extraEnv []string, args ...string) map[string]any {
	t.Helper()
	dir := t.TempDir()
	args = append(append([]string{}, args...),
		"--output-file-template", filepath.Join(dir, "{{ .Release.Namespace }}__{{ .Release.Name }}.yaml"), "write-values")
	helmfileRun(t, extraEnv, args...)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the values helmfile wrote: %v", err)
	}
	all := map[string]any{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		var values any
		if err := yaml.Unmarshal(b, &values); err != nil {
			t.Fatalf("decode %s: %v", e.Name(), err)
		}
		all[strings.Replace(strings.TrimSuffix(e.Name(), ".yaml"), "__", "/", 1)] = values
	}
	if len(all) == 0 {
		t.Fatalf("helmfile %s wrote no values; the assertions would pass vacuously", strings.Join(args, " "))
	}
	return all
}

func TestReleaseValuesOutsideLocalDevelopmentHoldNoSecret(t *testing.T) {
	names := secretValuedEnvNames(t)
	for _, env := range nonLocalEnvironments {
		// What a sync reads between the clusters' syncs, in every environment: none of it
		// is a secret, and without it some releases do not render.
		extraEnv := append([]string{
			"LOOP_RUNTIME_DB_HOST=db.example",
			"LOOP_RUNTIME_LOKI_ALB_DNS_NAME=internal-loki-test.us-east-1.elb.amazonaws.com",
			"LOOP_RUNTIME_METRICS_STORE_ALB_DNS_NAME=internal-metrics-store-test.us-east-1.elb.amazonaws.com",
			"OPENBAO_AWS_KMS_KEY_ID=arn:aws:kms:us-east-1:000000000000:key/test",
		}, environmentOutputs(env)...)
		for _, name := range names {
			extraEnv = append(extraEnv, name+"="+sentinelFor(name))
		}
		for _, helmfile := range syncedHelmfiles {
			t.Run(env+"/"+strings.TrimSuffix(helmfile, ".helmfile.yaml.gotmpl"), func(t *testing.T) {
				t.Parallel()
				for release, values := range allReleaseValues(t, helmfile, env, extraEnv) {
					var leaks []string
					yamlStrings(values, func(s string) {
						for _, name := range names {
							if strings.Contains(s, sentinelFor(name)) {
								leaks = append(leaks, fmt.Sprintf("the value of %s", name))
							}
						}
						for _, literal := range publicDevelopmentSecrets {
							if strings.Contains(s, literal) {
								leaks = append(leaks, fmt.Sprintf("the public development secret %q", literal))
							}
						}
					})
					if len(leaks) > 0 {
						sort.Strings(leaks)
						t.Errorf("%s: release values hold %s; outside local development a secret reaches the pod from a Kubernetes Secret, never from values", release, strings.Join(leaks, ", "))
					}
				}
			})
		}
	}
}

// Every environment says whether its secrets may be rendered from the sync's environment,
// so an environment added later cannot inherit that by omission, and the environments
// whose clusters outlive a session never do.
func TestEveryEnvironmentDeclaresWhetherItsSecretsAreLocal(t *testing.T) {
	for _, env := range helmfileEnvironments(t) {
		profile, _ := environmentFile(t, env)["profile"].(map[string]any)
		local, ok := profile["localSecrets"].(bool)
		if !ok {
			t.Errorf("environments/%s.yaml: profile.localSecrets = %v, want an explicit true or false", env, profile["localSecrets"])
			continue
		}
		for _, nonLocal := range nonLocalEnvironments {
			if env == nonLocal && local {
				t.Errorf("environments/%s.yaml: profile.localSecrets = true, want false: its clusters outlive a developer's session", env)
			}
		}
	}
}
