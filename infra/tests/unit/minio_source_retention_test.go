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

// A build's source lives in loop-runtime-builds under its digest, and a redeploy of a
// retained build downloads it again, however old the build is. The API collects those
// archives by reference (sourcearchive.Collector). An age rule on the bucket would delete
// the source of a build the platform still offers to redeploy, so the lifecycle job runs
// with a stand-in mc and the rules it leaves behind are checked: none on the sources, a
// 30-day one on the dependency cache, which has a bucket of its own for that reason.
func TestTheMinioLifecycleNeverExpiresBuildSources(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "helm", "minio", "lifecycle-job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var job struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Command []string `json:"command"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		if strings.Contains(doc, "kind: Job") {
			if err := yaml.Unmarshal([]byte(doc), &job); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(job.Spec.Template.Spec.Containers) != 1 || len(job.Spec.Template.Spec.Containers[0].Command) != 3 {
		t.Fatalf("the lifecycle job runs %+v, want one container with sh -c <script>", job.Spec.Template.Spec.Containers)
	}
	script := job.Spec.Template.Spec.Containers[0].Command[2]

	dir := t.TempDir()
	calls := filepath.Join(dir, "mc.calls")
	mc := "#!/bin/sh\necho \"$*\" >>\"" + calls + "\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "mc"), []byte(mc), 0o755); err != nil { //nolint:gosec // an executable stand-in
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // an executable stand-in
		t.Fatal(err)
	}
	run := exec.Command("bash", "-c", script)
	run.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "HOME="+dir, "MINIO_ROOT_USER=u", "MINIO_ROOT_PASSWORD=p")
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("lifecycle script: %v\n%s", err, out)
	}
	got, err := os.ReadFile(calls) //nolint:gosec // inside the test's directory
	if err != nil {
		t.Fatal(err)
	}
	var cacheRule, buildsCleared bool
	for _, line := range strings.Split(strings.TrimSpace(string(got)), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] != "ilm" || f[1] != "rule" {
			continue
		}
		target := f[len(f)-1]
		for _, a := range f {
			if strings.HasPrefix(a, "local/") {
				target = a
			}
		}
		switch {
		case f[2] == "add" && target == "local/loop-runtime-builds":
			t.Errorf("the job adds a lifecycle rule to the build sources: mc %s", line)
		case f[2] == "rm" && target == "local/loop-runtime-builds" && strings.Contains(line, "--all"):
			buildsCleared = true
		case f[2] == "add" && target == "local/loop-runtime-build-cache" && strings.Contains(line, "--expire-days 30"):
			cacheRule = true
		}
	}
	if !buildsCleared {
		t.Errorf("an install that already expires loop-runtime-builds keeps the rule: the job never removes it\n%s", got)
	}
	if !cacheRule {
		t.Errorf("the dependency cache has no 30-day rule on loop-runtime-build-cache\n%s", got)
	}
}
