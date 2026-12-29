// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The heavy-run gate (infra/tools/heavy-gate) compares a head with its base. A test that cannot
// run fails the same on both sides, so the comparison hides it: on 2026-12-29 the gate compared
// trees without .git, in an image without helmfile, jq and yq, and packages that outran go test's
// timeout, and reported no failure of 593 tests that never ran. These tests run gate-job.sh and
// gate-verdict.sh on a small module laid out as infra/tests is.

// gateTree is a loop-runtime tree in miniature: infra/tests with a unit and a charts package, one
// CI shard each, and the shard script of ci.yml.
type gateTree struct {
	t   *testing.T
	dir string
}

// The Docker test of the fixture calls a Require of its own, which dockertest.Declared takes for
// the real one as it reads only the call. It passes only where FIXTURE_DAEMON is set, as a real
// one passes only where a daemon answers.
const gateFixtureDocker = `package charts

import (
	"os"
	"testing"
)

type fixtureDocker struct{}

func (fixtureDocker) Require(t *testing.T) {
	if os.Getenv("FIXTURE_DAEMON") == "" {
		t.Fatal("no daemon")
	}
}

var dockertest fixtureDocker

func TestNeedsADaemon(t *testing.T) {
	dockertest.Require(t)
}

func TestChartRenders(t *testing.T) {}
`

func newGateTree(t *testing.T, unitTest string) *gateTree {
	t.Helper()
	g := &gateTree{t: t, dir: t.TempDir()}
	script, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "scripts", "package_shard.sh"))
	if err != nil {
		t.Fatal(err)
	}
	g.write(".github/scripts/package_shard.sh", string(script))
	// The module path is infra/tests' own, so that the copy of the list command builds here.
	g.write("infra/tests/go.mod", "module github.com/getloopscale/loop-runtime/infra/tests\n\ngo 1.26\n")
	for _, file := range []string{"dockertest.go", "list/main.go"} {
		source, err := os.ReadFile(filepath.Join(repoRoot(), "infra", "tests", "internal", "dockertest", file))
		if err != nil {
			t.Fatal(err)
		}
		g.write(filepath.Join("infra/tests/internal/dockertest", file), string(source))
	}
	g.write("infra/tests/unit/gate_test.go", unitTest)
	g.write("infra/tests/unit/testdata/ci-shards.tsv", "# shard, test, seconds\n0\tTestPasses\t1.00\n0\tTestUnderGate\t1.00\n")
	g.write("infra/tests/charts/charts_test.go", gateFixtureDocker)
	g.write("infra/tests/charts/testdata/ci-shards.tsv", "0\tTestNeedsADaemon\t1.00\n0\tTestChartRenders\t1.00\n")
	return g
}

func (g *gateTree) write(path, content string) {
	g.t.Helper()
	full := filepath.Join(g.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

// commit gives the tree the .git heavy-run's HEAVY_RUN_GIT=1 gives a job's tree.
func (g *gateTree) commit() *gateTree {
	g.t.Helper()
	for _, args := range [][]string{
		{"init", "-q"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "tree"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", g.dir}, args...)...).CombinedOutput(); err != nil {
			g.t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return g
}

// job runs gate-job.sh on the tree and returns its output and exit code.
func (g *gateTree) job(suites string, env ...string) (string, int) {
	g.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-job.sh"))
	cmd.Env = append(os.Environ(), append([]string{"GATE_ROOT=" + g.dir, "GATE_SUITES=" + suites, "FIXTURE_DAEMON="}, env...)...)
	return exitOf(g.t, cmd)
}

func verdict(t *testing.T, dirs ...string) (string, int) {
	t.Helper()
	return exitOf(t, exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-verdict.sh")}, dirs...)...))
}

func exitOf(t *testing.T, cmd *exec.Cmd) (string, int) {
	t.Helper()
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	default:
		t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
		return "", 0
	}
}

const gateUnitPasses = `package unit

import "testing"

func TestPasses(t *testing.T) {}

func TestUnderGate(t *testing.T) {}
`

func gateUnitWith(body string) string {
	return "package unit\n\nimport (\n\t\"fmt\"\n\t\"testing\"\n)\n\nvar _ = fmt.Sprint\n\nfunc TestPasses(t *testing.T) {}\n\nfunc TestUnderGate(t *testing.T) {\n" + body + "\n}\n"
}

func assertBlind(t *testing.T, out string, code int, why string) {
	t.Helper()
	if code != 4 || !strings.Contains(out, "GATE-BLIND") {
		t.Errorf("gate-job.sh exited %d, want 4 with a GATE-BLIND line, when %s:\n%s", code, why, out)
	}
}

func TestTheGateStopsOnATreeWithoutGit(t *testing.T) {
	out, code := newGateTree(t, gateUnitPasses).job("infra")
	assertBlind(t, out, code, "the tree has no .git")
	if !strings.Contains(out, "HEAVY_RUN_GIT=1") {
		t.Errorf("the GATE-BLIND line does not say how to give the tree a .git:\n%s", out)
	}
}

func TestTheGateStopsWhenATestCannotFindATool(t *testing.T) {
	g := newGateTree(t, gateUnitWith(`	t.Fatal("exec: \"helmfile\": executable file not found in $PATH")`)).commit()
	out, code := g.job("infra")
	assertBlind(t, out, code, "a test cannot find helmfile")
}

func TestTheGateStopsWhenAPackageRunsOutOfTime(t *testing.T) {
	g := newGateTree(t, gateUnitWith(`	fmt.Println("panic: test timed out after 10m0s")
	t.FailNow()`)).commit()
	out, code := g.job("infra")
	assertBlind(t, out, code, "a package outran go test's timeout")
}

func TestTheGateStopsWhenItCannotListTheDockerTests(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("infra/tests/internal/dockertest/list/main.go", "package main\n\nfunc main() {\n")
	out, code := g.commit().job("infra")
	assertBlind(t, out, code, "the list of the Docker tests does not build")
}

// A failure only the head has is RED, though each side's job ran to the end and exited 0.
func TestTheGateIsRedOnAFailureOnlyTheHeadHas(t *testing.T) {
	base := newGateTree(t, gateUnitPasses).commit()
	head := newGateTree(t, gateUnitWith(`	t.Error("the change broke this")`)).commit()
	docker := newGateTree(t, gateUnitPasses).commit()
	for _, side := range []*gateTree{base, head} {
		if out, code := side.job("infra"); code != 0 {
			t.Fatalf("gate-job.sh exited %d on a side with no blind spot:\n%s", code, out)
		}
	}
	if out, code := docker.job("infra-docker", "FIXTURE_DAEMON=1"); code != 0 {
		t.Fatalf("the Docker job exited %d:\n%s", code, out)
	}

	out, code := verdict(t, head.dir, base.dir, docker.dir)
	if code != 1 || !strings.Contains(out, "VERDICT RED") || !strings.Contains(out, "--- FAIL: TestUnderGate") {
		t.Errorf("gate-verdict.sh exited %d, want 1 with VERDICT RED naming TestUnderGate:\n%s", code, out)
	}
	if out, code := verdict(t, base.dir, base.dir, docker.dir); code != 0 || !strings.Contains(out, "VERDICT GREEN") {
		t.Errorf("gate-verdict.sh exited %d on a head equal to its base, want 0 with VERDICT GREEN:\n%s", code, out)
	}
}

// The infra suite leaves the Docker tests out, and the Docker job runs them alone: a Docker test
// that fails there makes the gate RED, and a head without a Docker job is never GREEN.
func TestTheGateRunsTheDockerTestsInTheirOwnJob(t *testing.T) {
	side := newGateTree(t, gateUnitPasses).commit()
	if out, code := side.job("infra"); code != 0 || strings.Contains(out, "rc=1") {
		t.Fatalf("the infra suite ran the Docker test where there is no daemon (exit %d):\n%s", code, out)
	}
	noDaemon := newGateTree(t, gateUnitPasses).commit()
	if out, code := noDaemon.job("infra-docker"); code != 0 {
		t.Fatalf("the Docker job exited %d:\n%s", code, out)
	}

	if out, code := verdict(t, side.dir, side.dir, noDaemon.dir); code != 1 || !strings.Contains(out, "TestNeedsADaemon") {
		t.Errorf("gate-verdict.sh exited %d with a failing Docker test, want 1 naming it:\n%s", code, out)
	}
	if out, code := verdict(t, side.dir, side.dir); code != 1 || !strings.Contains(out, "no Docker job") {
		t.Errorf("gate-verdict.sh exited %d without a Docker job, want 1:\n%s", code, out)
	}
}
