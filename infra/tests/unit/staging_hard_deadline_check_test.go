// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// infra/staging/hard-deadline-check.sh provokes a wedged build on staging and checks that
// the build reaper fails it at the hard deadline (#464). It takes about 65 minutes and
// creates a project and a build, so it must refuse to start while a deploy runs, while
// the host is loaded, or while a journey holds the journey lock. A refusal touches
// neither the API nor a cluster.

// fakeHardDeadlineBin writes the commands the script reaches before its first request:
// systemctl answers FAKE_DEPLOY_STATE, and kubectl and curl record that they ran.
func fakeHardDeadlineBin(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakes := map[string]string{
		"systemctl": "#!/usr/bin/env bash\necho \"$FAKE_DEPLOY_STATE\"\n[ \"$FAKE_DEPLOY_STATE\" = active ]\n",
		"kubectl":   "#!/usr/bin/env bash\necho \"kubectl $*\" >> \"$FAKE_CALLS\"\nexit 1\n",
		"curl":      "#!/usr/bin/env bash\necho \"curl\" >> \"$FAKE_CALLS\"\nexit 1\n",
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

type hardDeadlineRun struct {
	deployState string
	load        string
	holdLock    bool
}

func runHardDeadlineCheck(t *testing.T, r hardDeadlineRun) (string, error, string) {
	t.Helper()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Fatalf("infra/staging/hard-deadline-check.sh needs flock on PATH: %v", err)
	}
	dir := t.TempDir()
	bin := fakeHardDeadlineBin(t, dir)
	loadavg := filepath.Join(dir, "loadavg")
	if err := os.WriteFile(loadavg, []byte(r.load+" 1.00 1.00 1/100 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, "journey.lock")
	calls := filepath.Join(dir, "calls")
	jwt := filepath.Join(dir, "jwt")
	if err := os.WriteFile(jwt, []byte("not-a-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	if r.holdLock {
		holder := exec.Command("flock", lock, "sleep", "30")
		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
		deadline := time.Now().Add(5 * time.Second)
		for exec.Command("flock", "-n", lock, "true").Run() == nil {
			if time.Now().After(deadline) {
				t.Fatal("the lock holder never took the lock")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	run := exec.Command("bash", filepath.Join(repoRoot(), "infra/staging/hard-deadline-check.sh"))
	run.Env = append(os.Environ(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"FAKE_DEPLOY_STATE="+r.deployState,
		"FAKE_CALLS="+calls,
		"HARD_DEADLINE_LOADAVG="+loadavg,
		"HARD_DEADLINE_LOCK="+lock,
		"LOOP_RUNTIME_DOGFOOD_JWT_PATH="+jwt,
	)
	out, err := run.CombinedOutput()
	t.Logf("hard-deadline-check.sh:\n%s", out)
	called, _ := os.ReadFile(calls)
	return string(out), err, string(called)
}

func expectRefusal(t *testing.T, r hardDeadlineRun, reason string) {
	t.Helper()
	out, err, called := runHardDeadlineCheck(t, r)
	if err == nil {
		t.Fatal("the check started; want a refusal")
	}
	if !strings.Contains(out, reason) {
		t.Errorf("the refusal does not say %q", reason)
	}
	if called != "" {
		t.Errorf("a refusal reached the API or a cluster:\n%s", called)
	}
}

func TestHardDeadlineCheckRefusesWhileADeployRuns(t *testing.T) {
	expectRefusal(t, hardDeadlineRun{deployState: "active", load: "1.00"}, "deploy")
}

func TestHardDeadlineCheckRefusesWhileTheHostIsLoaded(t *testing.T) {
	expectRefusal(t, hardDeadlineRun{deployState: "inactive", load: "8.01"}, "load")
}

func TestHardDeadlineCheckRefusesWhileAJourneyHoldsTheLock(t *testing.T) {
	expectRefusal(t, hardDeadlineRun{deployState: "inactive", load: "1.00", holdLock: true}, "journey lock")
}
