// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopScale Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type lifecycleJobSpec struct {
	Spec struct {
		Template struct {
			Spec struct {
				Volumes []struct {
					Name     string          `json:"name"`
					EmptyDir *map[string]any `json:"emptyDir"`
				} `json:"volumes"`
				Containers []struct {
					Env []struct {
						Name      string  `json:"name"`
						Value     *string `json:"value"`
						ValueFrom *struct {
							SecretKeyRef *struct {
								Name string `json:"name"`
								Key  string `json:"key"`
							} `json:"secretKeyRef"`
						} `json:"valueFrom"`
					} `json:"env"`
					VolumeMounts []struct {
						Name      string `json:"name"`
						MountPath string `json:"mountPath"`
					} `json:"volumeMounts"`
					SecurityContext struct {
						ReadOnlyRootFilesystem bool `json:"readOnlyRootFilesystem"`
					} `json:"securityContext"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// The job signs in with the credentials the MinIO release really runs with: the
// Secret the chart writes for the release (its fullname is the release name), keys
// rootUser and rootPassword. A literal in the manifest is the empty template value.
// mc writes its configuration, so the directory it writes to must be a mounted,
// writable volume on a read-only root.
func TestTheMinioLifecycleJobUsesTheReleaseCredentialsAndAWritableConfig(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helm", "minio", "lifecycle-job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var job lifecycleJobSpec
	if err := yaml.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("the lifecycle job has %d containers, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	want := map[string]string{"MINIO_ROOT_USER": "rootUser", "MINIO_ROOT_PASSWORD": "rootPassword"}
	env := map[string]string{}
	for _, e := range c.Env {
		if key, ok := want[e.Name]; ok {
			if e.Value != nil || e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil {
				t.Fatalf("%s is not read from a Secret: %+v", e.Name, e)
			}
			ref := e.ValueFrom.SecretKeyRef
			if ref.Name != minioReleaseName(t) || ref.Key != key {
				t.Fatalf("%s reads %s/%s, want %s/%s", e.Name, ref.Name, ref.Key, minioReleaseName(t), key)
			}
			delete(want, e.Name)
		}
		if e.Value != nil {
			env[e.Name] = *e.Value
		}
	}
	if len(want) > 0 {
		t.Fatalf("the lifecycle job does not set %v", want)
	}
	if !c.SecurityContext.ReadOnlyRootFilesystem {
		t.Fatal("the lifecycle job's root filesystem is writable; this test checks the config dir on a read-only root")
	}
	emptyDirs := map[string]bool{}
	for _, v := range pod.Volumes {
		emptyDirs[v.Name] = v.EmptyDir != nil
	}
	for _, name := range []string{"MC_CONFIG_DIR", "HOME"} {
		dir, ok := env[name]
		if !ok {
			t.Fatalf("the lifecycle job does not set %s", name)
		}
		mounted := false
		for _, m := range c.VolumeMounts {
			if emptyDirs[m.Name] && (dir == m.MountPath || strings.HasPrefix(dir, strings.TrimSuffix(m.MountPath, "/")+"/")) {
				mounted = true
			}
		}
		if !mounted {
			t.Fatalf("%s=%s is not on a mounted emptyDir (mounts %+v): mc cannot write its configuration", name, dir, c.VolumeMounts)
		}
	}
}

// minioReleaseName is the name of the MinIO release in the core helmfile, after
// checking it uses the official chart and no environment points it at another Secret.
func minioReleaseName(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helmfile", "core.helmfile.yaml.gotmpl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "chart: minio/minio" {
			for j := i; j >= 0 && j > i-10; j-- {
				if name, ok := strings.CutPrefix(strings.TrimSpace(lines[j]), "- name: "); ok {
					values, _ := filepath.Glob(filepath.Join(repoRoot(), "infra", "helm", "minio", "values*.yaml"))
					for _, f := range values {
						b, _ := os.ReadFile(f) //nolint:gosec // a repository file
						for _, vl := range strings.Split(string(b), "\n") {
							if strings.HasPrefix(vl, "existingSecret:") && strings.TrimSpace(strings.TrimPrefix(vl, "existingSecret:")) != `""` {
								t.Fatalf("%s points MinIO at another Secret: %s", f, vl)
							}
						}
					}
					return name
				}
			}
		}
	}
	t.Fatal("the core helmfile has no release of chart minio/minio")
	return ""
}

// The core install applies the lifecycle job only where the environment runs the
// in-cluster MinIO: elsewhere the job would wait for a MinIO that does not exist.
func TestTheCoreInstallAppliesTheLifecycleJobOnlyWithTheInClusterMinio(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles", "infra.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var tf struct {
		Tasks map[string]struct {
			Cmds []any `json:"cmds"`
		} `json:"tasks"`
	}
	if err := yaml.Unmarshal(raw, &tf); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, c := range tf.Tasks["infra:install:core"].Cmds {
		cmd, _ := c.(string)
		if strings.Contains(cmd, "lifecycle-job.yaml") || strings.Contains(cmd, "minio-lifecycle-setup") {
			script += strings.ReplaceAll(cmd, "{{.CORE_CONTEXT}}", "core") + "\n"
		}
	}
	for _, tc := range []struct {
		env     string
		applied bool
	}{{"standalone-multi", true}, {"staging", false}, {"preprod", false}} {
		t.Run(tc.env, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			kubectl := "#!/bin/sh\necho \"$*\" >>" + calls + "\nexit 0\n"
			if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil { //nolint:gosec // an executable stand-in
				t.Fatal(err)
			}
			run := exec.Command("bash", "-ec", script)
			run.Dir = repoRoot()
			run.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "LOOP_RUNTIME_HELMFILE_ENV="+tc.env)
			if out, err := run.CombinedOutput(); err != nil {
				t.Fatalf("the lifecycle step failed: %v\n%s", err, out)
			}
			b, _ := os.ReadFile(calls) //nolint:gosec // inside the test's directory
			applied := strings.Contains(string(b), "apply -f infra/helm/minio/lifecycle-job.yaml")
			if applied != tc.applied {
				t.Fatalf("in %s the lifecycle job applied = %v, want %v (kubectl calls: %q)", tc.env, applied, tc.applied, b)
			}
		})
	}
}
