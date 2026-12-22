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
			kubectl := lifecycleKubectl(calls, filepath.Join(dir, "applied"))
			helm := "#!/bin/sh\nprintf '%s' '{\"mcImage\":{\"repository\":\"r/mc\",\"tag\":\"t\"}}'\n"
			for name, body := range map[string]string{"kubectl": kubectl, "helm": helm} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
					t.Fatal(err)
				}
			}
			run := exec.Command("bash", "-c", script) // as Task runs a command: no errexit unless the script sets it
			run.Dir = repoRoot()
			run.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "LOOP_RUNTIME_HELMFILE_ENV="+tc.env)
			if out, err := run.CombinedOutput(); err != nil {
				t.Fatalf("the lifecycle step failed: %v\n%s", err, out)
			}
			b, _ := os.ReadFile(calls) //nolint:gosec // inside the test's directory
			applied := strings.Contains(string(b), "create -f")
			if applied != tc.applied {
				t.Fatalf("in %s the lifecycle job applied = %v, want %v (kubectl calls: %q)", tc.env, applied, tc.applied, b)
			}
		})
	}
}

// The lifecycle job runs mc from the image the MinIO release itself runs it from
// (the release's effective mcImage): each profile pulls it from its own registry,
// and a pin the job cannot pull would fail the install. The install reads it
// from the installed release and refuses to apply the job without one.
func TestTheLifecycleJobRunsTheMcImageOfTheMinioRelease(t *testing.T) {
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
	for name, tc := range map[string]struct {
		values, want, helmExit string
		readsNothing           bool // the read of the image succeeds and prints nothing
	}{
		"platform registry": {values: `{"mcImage":{"repository":"ghcr.io/acme/loopruntime-clone-runner","tag":"develop-abc1234"}}`, want: "ghcr.io/acme/loopruntime-clone-runner:develop-abc1234", helmExit: "0"},
		"bare self-host":    {values: `{"mcImage":{"repository":"loopruntime-clone-runner","tag":"v0.1.0"}}`, want: "loopruntime-clone-runner:v0.1.0", helmExit: "0"},
		"no mcImage":        {values: `{}`, helmExit: "0"},
		// helm prints values and then fails: what it printed is not the release's.
		"helm fails after printing values": {values: `{"mcImage":{"repository":"r/mc","tag":"t"}}`, helmExit: "1"},
		// The read succeeds with no output at all: no image, not an empty one.
		"the read prints nothing": {values: `{"mcImage":{"repository":"r/mc","tag":"t"}}`, helmExit: "0", readsNothing: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			applied := filepath.Join(dir, "applied")
			stubs := map[string]string{
				"kubectl": lifecycleKubectl(filepath.Join(dir, "calls"), applied),
				// The release is read in the core cluster, the one the job is applied to.
				"helm": "#!/bin/sh\n[ \"$HELM_KUBECONTEXT\" = core ] || { echo \"helm ran in context '$HELM_KUBECONTEXT'\" >&2; exit 1; }\ncase \"$*\" in *'get values minio'*) printf '%s' \"$VALUES\"; exit \"$HELM_EXIT\" ;; esac\nexit 0\n",
			}
			if tc.readsNothing {
				yq, err := exec.LookPath("yq")
				if err != nil {
					t.Fatal(err)
				}
				stubs["yq"] = "#!/bin/sh\ncase \"$*\" in *mcImage.repository*) cat >/dev/null; exit 0 ;; esac\nexec " + yq + " \"$@\"\n"
			}
			for n, body := range stubs {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(body), 0o755); err != nil { //nolint:gosec // an executable stand-in
					t.Fatal(err)
				}
			}
			run := exec.Command("bash", "-c", script) // as Task runs a command: no errexit unless the script sets it
			run.Dir = repoRoot()
			run.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "LOOP_RUNTIME_HELMFILE_ENV=standalone-multi", "VALUES="+tc.values, "HELM_EXIT="+tc.helmExit)
			out, err := run.CombinedOutput()
			got, _ := os.ReadFile(applied) //nolint:gosec // inside the test's directory
			if tc.want == "" {
				if err == nil || len(got) > 0 {
					t.Fatalf("with no mcImage read from the release the step applied the job (err=%v):\n%s", err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("the lifecycle step failed: %v\n%s", err, out)
			}
			var job struct {
				Spec struct {
					Template struct {
						Spec struct {
							InitContainers []struct{ Image string } `json:"initContainers"`
							Containers     []struct{ Image string } `json:"containers"`
						} `json:"spec"`
					} `json:"template"`
				} `json:"spec"`
			}
			if err := yaml.Unmarshal(got, &job); err != nil {
				t.Fatalf("the applied job does not parse: %v\n%s", err, got)
			}
			pod := job.Spec.Template.Spec
			if len(pod.Containers) != 1 || pod.Containers[0].Image != tc.want {
				t.Fatalf("the job runs %+v, want %s", pod.Containers, tc.want)
			}
			for _, c := range pod.InitContainers {
				if c.Image != tc.want {
					t.Fatalf("an init container pulls %s, an image the release does not use", c.Image)
				}
			}
		})
	}
}

// lifecycleKubectl is a stand-in kubectl for the lifecycle step: it records its
// calls, keeps the Job it is asked to create and answers for that Job, by the
// UID it returned and the image the Job names, with the state in FAKE_JOB
// (Complete when unset).
func lifecycleKubectl(calls, applied string) string {
	return "#!/bin/sh\necho \"$*\" >>" + calls + "\n" +
		"case \"$*\" in\n" +
		"  *'create -f -'*) cat >" + applied + "; echo uid-1 ;;\n" +
		"  *'get jobs -l'*) ;;\n" +
		"  *'get job '*) echo \"uid-1 $(yq -r '.spec.template.spec.containers[0].image' " + applied + ") ${FAKE_JOB:-Complete}\" ;;\n" +
		"esac\nexit 0\n"
}
