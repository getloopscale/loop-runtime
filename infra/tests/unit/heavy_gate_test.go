// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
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

// withChartFetch gives the tree a chart-mirror.sh with the fetch command, which records its
// arguments and fails when FIXTURE_FETCH_FAILS is set.
func (g *gateTree) withChartFetch() *gateTree {
	g.t.Helper()
	g.write("infra/staging/chart-mirror.sh", "case \"$1\" in\n  fetch) echo \"$*\" >> \""+filepath.Join(g.dir, "fetch-calls")+"\"; [ -z \"${FIXTURE_FETCH_FAILS:-}\" ] ;;\nesac\n")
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

// verdict runs gate-verdict.sh over a base without a green CI gate, the comparison alone.
func verdict(t *testing.T, dirs ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-verdict.sh")}, dirs...)...)
	cmd.Env = append(os.Environ(), "GATE_BASE_CI=not-green")
	return exitOf(t, cmd)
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
	if out, code := docker.job("infra-docker", "FIXTURE_DAEMON=1", gateDaemon(t)); code != 0 {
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
	if out, code := noDaemon.job("infra-docker", gateDaemon(t)); code != 0 {
		t.Fatalf("the Docker job exited %d:\n%s", code, out)
	}

	if out, code := verdict(t, side.dir, side.dir, noDaemon.dir); code != 1 || !strings.Contains(out, "TestNeedsADaemon") {
		t.Errorf("gate-verdict.sh exited %d with a failing Docker test, want 1 naming it:\n%s", code, out)
	}
	if out, code := verdict(t, side.dir, side.dir); code != 1 || !strings.Contains(out, "no Docker job") {
		t.Errorf("gate-verdict.sh exited %d without a Docker job, want 1:\n%s", code, out)
	}
}

// One shard runs alone, so that each shard of a gate runs in a job of its own.
func TestTheGateRunsOneShardAlone(t *testing.T) {
	g := newGateTree(t, gateUnitWith(`	t.Error("the change broke this")`))
	g.write("infra/tests/unit/testdata/ci-shards.tsv", "0\tTestPasses\t1.00\n1\tTestUnderGate\t1.00\n")
	g.commit()
	for shard, want := range map[string]bool{"infra-unit-0": false, "infra-unit-1": true} {
		if out, code := g.job(shard); code != 0 {
			t.Fatalf("gate-job.sh %s exited %d:\n%s", shard, code, out)
		}
		fails, err := os.ReadFile(filepath.Join(g.dir, shard+".fails"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(fails), "--- FAIL: TestUnderGate"); got != want {
			t.Errorf("%s.fails names TestUnderGate: %v, want %v:\n%s", shard, got, want, fails)
		}
	}
}

const gateDevelop = "1111111111111111111111111111111111111111"

// gateJobOut writes the heavy-run output of a job that ran on develop's tip gateDevelop and ended.
func gateJobOut(t *testing.T, ended bool) string {
	t.Helper()
	text := "heavy-run: git: /srv/test-runner/x is commit 2222222222222222222222222222222222222222 on " + gateDevelop + " (origin/develop 1 deep)\n"
	if ended {
		text += "heavy-run: x exited 0\n"
	}
	path := filepath.Join(t.TempDir(), "job.out")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// collect runs gate-collect.sh on a manifest of "<part> <dir> <out-file> <cache-dir>" lines and
// returns the side's directory.
func collect(t *testing.T, lines ...string) (string, string, int) {
	t.Helper()
	manifest := filepath.Join(t.TempDir(), "side.gate")
	if err := os.WriteFile(manifest, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	side := filepath.Join(t.TempDir(), "side")
	out, code := exitOf(t, exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-collect.sh"), manifest, side))
	return side, out, code
}

// Each side may cut its shards in another place: a test that fails on both sides is the same
// failure whichever shard ran it, and only a failure the base lacks is RED.
func TestTheGateComparesTheShardsOfASideAsOneSuite(t *testing.T) {
	broken := gateUnitWith(`	t.Error("broken on both sides")`)
	base := newGateTree(t, broken)
	base.write("infra/tests/unit/testdata/ci-shards.tsv", "0\tTestPasses\t1.00\n0\tTestUnderGate\t1.00\n")
	head := newGateTree(t, broken)
	head.write("infra/tests/unit/testdata/ci-shards.tsv", "0\tTestPasses\t1.00\n1\tTestUnderGate\t1.00\n")
	docker := newGateTree(t, gateUnitPasses).commit()
	for _, run := range []struct {
		side  *gateTree
		parts []string
	}{{base.commit(), []string{"infra-unit-0", "infra-charts-0"}}, {head.commit(), []string{"infra-unit-0", "infra-unit-1", "infra-charts-0"}}} {
		for _, part := range run.parts {
			if out, code := run.side.job(part); code != 0 {
				t.Fatalf("gate-job.sh %s exited %d:\n%s", part, code, out)
			}
		}
	}
	if out, code := docker.job("infra-docker", "FIXTURE_DAEMON=1", gateDaemon(t)); code != 0 {
		t.Fatalf("the Docker job exited %d:\n%s", code, out)
	}
	ended := gateJobOut(t, true)
	baseSide, out, code := collect(t, "infra-unit-0 "+base.dir+" "+ended+" -", "infra-charts-0 "+base.dir+" "+ended+" -")
	if code != 0 {
		t.Fatalf("gate-collect.sh exited %d on the base:\n%s", code, out)
	}
	headLines := []string{"infra-unit-0 " + head.dir + " " + ended + " -", "infra-unit-1 " + head.dir + " " + ended + " -", "infra-charts-0 " + head.dir + " " + ended + " -"}
	headSide, out, code := collect(t, headLines...)
	if code != 0 {
		t.Fatalf("gate-collect.sh exited %d on the head:\n%s", code, out)
	}
	if out, code := verdict(t, headSide, baseSide, docker.dir); code != 0 || !strings.Contains(out, "VERDICT GREEN") {
		t.Errorf("gate-verdict.sh exited %d on a failure both sides have in other shards, want 0 with VERDICT GREEN:\n%s", code, out)
	}

	fixed := newGateTree(t, gateUnitPasses).commit()
	if out, code := fixed.job("infra-unit-0"); code != 0 {
		t.Fatalf("gate-job.sh exited %d:\n%s", code, out)
	}
	fixedSide, out, code := collect(t, "infra-unit-0 "+fixed.dir+" "+ended+" -", "infra-charts-0 "+base.dir+" "+ended+" -")
	if code != 0 {
		t.Fatalf("gate-collect.sh exited %d:\n%s", code, out)
	}
	if out, code := verdict(t, headSide, fixedSide, docker.dir); code != 1 || !strings.Contains(out, "--- FAIL: TestUnderGate") {
		t.Errorf("gate-verdict.sh exited %d on a failure only the head has, want 1 naming TestUnderGate:\n%s", code, out)
	}
}

// A side whose jobs have not all ended has no verdict yet, and a part that did not run to the
// end leaves the side without gate.done, which the verdict reads as RED.
func TestTheGateWaitsForEveryPartOfASide(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).withChartFetch().commit()
	if out, code := g.job("infra-unit-0"); code != 0 {
		t.Fatalf("gate-job.sh exited %d:\n%s", code, out)
	}
	if _, out, code := collect(t, "infra-unit-0 "+g.dir+" "+gateJobOut(t, false)+" -"); code != 3 {
		t.Errorf("gate-collect.sh exited %d with a job still running, want 3:\n%s", code, out)
	}
	side, out, code := collect(t, "infra-unit-0 "+g.dir+" "+gateJobOut(t, true)+" -", "infra-charts-0 "+t.TempDir()+" "+gateJobOut(t, true)+" -")
	if code != 0 {
		t.Fatalf("gate-collect.sh exited %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(side, "gate.done")); err == nil || !strings.Contains(out, "infra-charts-0 did not run to the end") {
		t.Errorf("a side with a part that did not run to the end has gate.done or does not name the part:\n%s", out)
	}
}

// A clean base part is kept for the next gate on the same base; one with a blind spot, or one
// heavy-run put on another develop tip than the cache's name says, is not.
func TestTheGateKeepsOnlyACleanBasePart(t *testing.T) {
	clean := newGateTree(t, gateUnitPasses).commit()
	if out, code := clean.job("infra-unit-0"); code != 0 {
		t.Fatalf("gate-job.sh exited %d:\n%s", code, out)
	}
	blind := newGateTree(t, gateUnitWith(`	t.Fatal("exec: \"helm\": executable file not found in $PATH")`)).commit()
	if out, code := blind.job("infra-unit-0"); code != 4 {
		t.Fatalf("gate-job.sh exited %d, want 4:\n%s", code, out)
	}
	cache := t.TempDir()
	keep := func(dir, develop string) string {
		return filepath.Join(cache, "base-"+develop+"-key", filepath.Base(dir), "infra-unit-0")
	}
	ended := gateJobOut(t, true)
	other := strings.Repeat("3", 40)
	if _, out, code := collect(t,
		"infra-unit-0 "+clean.dir+" "+ended+" "+keep(clean.dir, gateDevelop),
		"infra-unit-0 "+blind.dir+" "+ended+" "+keep(blind.dir, gateDevelop),
		"infra-unit-0 "+clean.dir+" "+ended+" "+keep(clean.dir, other)); code != 0 {
		t.Fatalf("gate-collect.sh exited %d:\n%s", code, out)
	}
	for _, c := range []struct {
		path string
		want bool
		why  string
	}{
		{keep(clean.dir, gateDevelop), true, "a clean part"},
		{keep(blind.dir, gateDevelop), false, "a part with a blind spot"},
		{keep(clean.dir, other), false, "a part that ran on another develop tip"},
	} {
		_, err := os.Stat(filepath.Join(c.path, "gate.done"))
		if got := err == nil; got != c.want {
			t.Errorf("%s is kept: %v, want %v (%s)", c.why, got, c.want, c.path)
		}
	}
}

// A package that does not build proves nothing, though the base fails the same way: its tests
// never ran on either side.
func TestTheGateStopsWhenAPackageDoesNotBuild(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("infra/tests/unit/broken_test.go", "package unit\n\nfunc TestBroken(t *testing.T) { undefined() }\n")
	out, code := g.commit().job("infra")
	assertBlind(t, out, code, "the unit package does not build")
}

// A module the job cannot download (a private one, on a runner without the credential) leaves
// every package that needs it as [setup failed].
func TestTheGateStopsWhenAModuleCannotBeDownloaded(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("infra/tests/go.mod", "module github.com/getloopscale/loop-runtime/infra/tests\n\ngo 1.26\n\nrequire github.com/getloopscale/gate-fixture v1.0.0\n")
	g.write("infra/tests/unit/needs_module_test.go", "package unit\n\nimport _ \"github.com/getloopscale/gate-fixture\"\n")
	out, code := g.commit().job("infra", "GOPROXY=off", "GOFLAGS=-mod=mod")
	assertBlind(t, out, code, "a module cannot be downloaded")
}

// A Docker test that finds no daemon did not run: the Docker job stops before it, and a declared
// test that reaches dockertest.Require without a daemon anywhere else is a blind spot too.
func TestTheGateStopsWhereNoDockerDaemonAnswers(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).commit()
	out, code := g.job("infra-docker", "PATH="+gateFakeDocker(t, 1)+":"+os.Getenv("PATH"))
	assertBlind(t, out, code, "the Docker job has no daemon")
	for _, shard := range []string{"api-db-0", "api-db-4"} {
		out, code = g.job(shard, "PATH="+gateFakeDocker(t, 1)+":"+os.Getenv("PATH"))
		assertBlind(t, out, code, shard+" has no daemon")
		if !strings.Contains(out, "no Docker daemon answers") {
			t.Errorf("%s's GATE-BLIND line does not say the daemon is missing:\n%s", shard, out)
		}
	}

	run := newGateTree(t, gateUnitWith(`	t.Fatalf("docker does not answer, and CI must run this test: exit status 1")`)).commit()
	out, code = run.job("infra")
	assertBlind(t, out, code, "a test says docker does not answer")
}

// gateFakeDocker puts a docker on PATH that exits with code.
func gateFakeDocker(t *testing.T, code int) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fmt.Sprintf("#!/bin/sh\nexit %d\n", code)), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The base fails the same way only proves the base is blind too: the verdict is RED.
func TestTheGateIsRedWhenTheBaseIsBlind(t *testing.T) {
	clean := newGateTree(t, gateUnitPasses).commit()
	blind := newGateTree(t, gateUnitWith(`	t.Fatal("exec: \"helm\": executable file not found in $PATH")`)).commit()
	docker := newGateTree(t, gateUnitPasses).commit()
	if out, code := clean.job("infra"); code != 0 {
		t.Fatalf("gate-job.sh exited %d:\n%s", code, out)
	}
	blind.job("infra")
	if out, code := docker.job("infra-docker", "FIXTURE_DAEMON=1", gateDaemon(t)); code != 0 {
		t.Fatalf("the Docker job exited %d:\n%s", code, out)
	}
	if out, code := verdict(t, clean.dir, blind.dir, docker.dir); code != 1 || !strings.Contains(out, "base") {
		t.Errorf("gate-verdict.sh exited %d on a blind base, want 1 naming the base:\n%s", code, out)
	}
}

// gateDaemon is the PATH of a Docker job whose daemon answers.
func gateDaemon(t *testing.T) string {
	t.Helper()
	return "PATH=" + gateFakeDocker(t, 0) + ":" + os.Getenv("PATH")
}

const gateFixtureModule = "github.com/getloopscale/gate-fixture"

// gateModuleProxy writes gate-fixture v1.0.0 in the layout of a module cache's download
// directory, which is also a module proxy's, under dir.
func gateModuleProxy(t *testing.T, dir string) {
	t.Helper()
	gateModuleProxyOf(t, dir, gateFixtureModule)
}

// gateModuleProxyOf writes module at v1.0.0, with one package of the module's base name.
func gateModuleProxyOf(t *testing.T, dir, module string) {
	t.Helper()
	gateFixtureModule := module
	at := filepath.Join(dir, "cache", "download", gateFixtureModule, "@v")
	if err := os.MkdirAll(at, 0o755); err != nil {
		t.Fatal(err)
	}
	mod := "module " + gateFixtureModule + "\n\ngo 1.26\n"
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, body := range map[string]string{"go.mod": mod, "fixture.go": "package " + strings.ReplaceAll(filepath.Base(module), "-", "") + "\n\nconst Name = \"" + module + "\"\n"} {
		w, err := z.Create(gateFixtureModule + "@v1.0.0/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"v1.0.0.mod": []byte(mod), "v1.0.0.zip": buf.Bytes(), "v1.0.0.info": []byte(`{"Version":"v1.0.0"}`), "list": []byte("v1.0.0\n")} {
		if err := os.WriteFile(filepath.Join(at, name), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// dispatch runs gate-dispatch.sh for one part on a host root with a heavy-run that only records
// what it was asked, and the module cache gomod.
func dispatch(t *testing.T, src, gomod string) (string, string, int) {
	t.Helper()
	job, _, out, code := dispatchPart(t, src, gomod, "infra-unit-0")
	return job, out, code
}

// dispatchPart runs gate-dispatch.sh for part, with base 3333...; it also returns the manifest and
// what the stand-in heavy-run was run with.
func dispatchPart(t *testing.T, src, gomod, part string) (string, string, string, int) {
	t.Helper()
	return dispatchPartWith(t, src, gomod, part, "-")
}

// dispatchPartWith is dispatchPart with extra, the heavy-run settings heavy-gate.sh start gives
// the side ("-" for none).
func dispatchPartWith(t *testing.T, src, gomod, part, extra string) (string, string, string, int) {
	t.Helper()
	root := t.TempDir()
	if err := os.Rename(src, filepath.Join(root, "g-head-src")); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	ran := filepath.Join(t.TempDir(), "ran")
	stand := "#!/bin/sh\necho \"HEAVY_RUN_GIT=$HEAVY_RUN_GIT HEAVY_RUN_GIT_DEPTH=$HEAVY_RUN_GIT_DEPTH HEAVY_RUN_GIT_BASE=$HEAVY_RUN_GIT_BASE HEAVY_RUN_MIN_CPUS=$HEAVY_RUN_MIN_CPUS $*\" >> " + ran + "\necho \"heavy-run: $1 exited 0\"\n"
	if err := os.WriteFile(filepath.Join(bin, "heavy-run"), []byte(stand), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-dispatch.sh"), "g", "head", "go", "-", "0", extra, strings.Repeat("3", 40), part)
	cmd.Env = append(os.Environ(), "HEAVY_GATE_ROOT="+root, "HEAVY_GATE_GOMODCACHE="+gomod, "PATH="+bin+":"+os.Getenv("PATH"))
	out, code := exitOf(t, cmd)
	manifest, _ := os.ReadFile(filepath.Join(root, "g-head.gate"))
	// The jobs run in the background: the stand-in has written its line once the manifest names
	// the job and the dispatch has returned, but not always before; wait for it, a bounded time.
	var calls []byte
	for i := 0; i < 250 && len(calls) == 0; i++ {
		calls, _ = os.ReadFile(ran)
		if len(calls) == 0 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return filepath.Join(root, "g-head-"+part), string(manifest) + "\n" + string(calls), out, code
}

// An EC2 runner has no GitHub credential for the private modules. The job's tree brings them
// from the ops host's module cache as a module proxy, and a private module missing there stops
// the dispatch with its name instead of a job whose packages cannot load.
func TestTheGateBringsThePrivateModulesToTheJob(t *testing.T) {
	gomod := t.TempDir()
	gateModuleProxy(t, gomod)
	tree := func() string {
		src := t.TempDir()
		sum := gateFixtureModule + " v1.0.0 h1:x=\n" + gateFixtureModule + " v1.0.0/go.mod h1:y=\n"
		if err := os.WriteFile(filepath.Join(src, "go.sum"), []byte(sum), 0o644); err != nil {
			t.Fatal(err)
		}
		return src
	}
	job, out, code := dispatch(t, tree(), gomod)
	if code != 0 {
		t.Fatalf("gate-dispatch.sh exited %d:\n%s", code, out)
	}
	for _, name := range []string{"v1.0.0.mod", "v1.0.0.zip", "v1.0.0.info", "list"} {
		if _, err := os.Stat(filepath.Join(job, "node_modules", ".gate-goproxy", gateFixtureModule, "@v", name)); err != nil {
			t.Errorf("the job's tree has no %s of %s: %v\n%s", name, gateFixtureModule, err, out)
		}
	}
	if _, out, code := dispatch(t, tree(), t.TempDir()); code == 0 || !strings.Contains(out, gateFixtureModule+"@v1.0.0") {
		t.Errorf("gate-dispatch.sh exited %d with the private module missing from the ops host, want an error naming it:\n%s", code, out)
	}
}

// With the proxy in its tree, a job where the private module cannot be fetched from GitHub (a
// runner without the credential) builds and runs its tests.
func TestTheGateReadsThePrivateModulesFromTheProxy(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("infra/tests/go.mod", "module github.com/getloopscale/loop-runtime/infra/tests\n\ngo 1.26\n\nrequire "+gateFixtureModule+" v1.0.0\n")
	g.write("infra/tests/unit/needs_module_test.go", "package unit\n\nimport _ \""+gateFixtureModule+"\"\n")
	proxy := t.TempDir()
	gateModuleProxy(t, proxy)
	if err := os.MkdirAll(filepath.Join(g.dir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(proxy, "cache", "download"), filepath.Join(g.dir, "node_modules", ".gate-goproxy")); err != nil {
		t.Fatal(err)
	}
	out, code := g.commit().job("infra", "GOPRIVATE=github.com/getloopscale/*", "GOFLAGS=-mod=mod -modcacherw", "GOMODCACHE="+t.TempDir())
	if code != 0 {
		t.Errorf("gate-job.sh exited %d with the private module in the tree's proxy, want 0:\n%s", code, out)
	}
}

// CI builds in a Go workspace with the private contracts module beside the tree
// (.github/actions/private-go-workspace), and a module may import contracts without requiring
// it in its own go.mod: the job builds the same workspace, so such a package builds there too.
func TestTheGateBuildsInCIsGoWorkspace(t *testing.T) {
	const contracts = "github.com/getloopscale/contracts"
	g := newGateTree(t, "package unit\n\nimport (\n\t\"testing\"\n\n\t\""+contracts+"\"\n)\n\nfunc TestPasses(t *testing.T) { _ = contracts.Name }\n\nfunc TestUnderGate(t *testing.T) {}\n")
	g.write("go.work", "go 1.26\n\nuse (\n\t../loop-runtime-contracts\n\t./infra/tests\n)\n")
	g.write("api/go.mod", "module github.com/getloopscale/loop-runtime/api\n\ngo 1.26\n\nrequire "+contracts+" v1.0.0\n")
	proxy := t.TempDir()
	gateModuleProxyOf(t, proxy, contracts)
	if err := os.MkdirAll(filepath.Join(g.dir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(proxy, "cache", "download"), filepath.Join(g.dir, "node_modules", ".gate-goproxy")); err != nil {
		t.Fatal(err)
	}
	out, code := g.commit().job("infra-unit-0", "GOFLAGS=-modcacherw", "GOMODCACHE="+t.TempDir())
	if code != 0 || strings.Contains(out, "rc=1") {
		t.Errorf("gate-job.sh exited %d on a package that builds only in CI's workspace, want 0 and rc=0:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(g.dir, "node_modules")); err == nil {
		t.Errorf("the module proxy stayed in the tree, where tests that walk it read it")
	}
}

// The api suite runs without PostgreSQL, where the database tests skip: a head that ran api is
// GREEN only with a Docker job that ran them against a database (api-db).
func TestTheGateIsRedWhenTheDatabaseTestsDidNotRun(t *testing.T) {
	head, docker := t.TempDir(), t.TempDir()
	for dir, files := range map[string][]string{head: {"api.fails", "api.blind", "gate.done"}, docker: {"gate.done"}} {
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if out, code := verdict(t, head, head, docker); code != 1 || !strings.Contains(out, "no Docker job ran api-db") {
		t.Errorf("gate-verdict.sh exited %d on a head that ran api without api-db, want 1 naming api-db:\n%s", code, out)
	}
	for _, f := range []string{"api-db.fails", "api-db.blind"} {
		if err := os.WriteFile(filepath.Join(docker, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, code := verdict(t, head, head, docker); code != 0 {
		t.Errorf("gate-verdict.sh exited %d with api-db clean, want 0:\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(docker, "api-db.fails"), []byte("--- FAIL: step migrations\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := verdict(t, head, head, docker); code != 1 || !strings.Contains(out, "step migrations") {
		t.Errorf("gate-verdict.sh exited %d with a failing api-db step, want 1 naming it:\n%s", code, out)
	}
}

// A package's shards run at once in one job, each on a copy of the tree of its own, as CI runs
// each on a runner of its own, and the failures of every shard reach the package's suite.
func TestTheGateRunsEveryShardOfAPackageAtOnce(t *testing.T) {
	g := newGateTree(t, `package unit

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPasses(t *testing.T) { tree(t) }

func TestUnderGate(t *testing.T) {
	tree(t)
	t.Error("the change broke this")
}

func tree(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	t.Log("tree=" + dir + "=")
}
`)
	g.write("infra/tests/unit/testdata/ci-shards.tsv", "0\tTestPasses\t1.00\n1\tTestUnderGate\t1.00\n")
	if out, code := g.commit().job("infra-unit"); code != 0 {
		t.Fatalf("gate-job.sh infra-unit exited %d:\n%s", code, out)
	}
	log, err := os.ReadFile(filepath.Join(g.dir, "infra-unit.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"=== shard unit 0", "=== shard unit 1", "--- PASS: TestPasses", "the change broke this"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("infra-unit.log has no %q:\n%s", want, log)
		}
	}
	trees := regexp.MustCompile(`tree=([^=]+)=`).FindAllStringSubmatch(string(log), -1)
	if len(trees) != 2 || trees[0][1] == trees[1][1] {
		t.Errorf("the two shards did not each run on a tree of its own: %v\n%s", trees, log)
	}
	fails, err := os.ReadFile(filepath.Join(g.dir, "infra-unit.fails"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fails), "--- FAIL: TestUnderGate") {
		t.Errorf("infra-unit.fails does not name the failure of shard 1:\n%s", fails)
	}
}

// The shards of a package start together, each in a tree of its own: on a cold build cache each
// compiled the package's dependencies at once, and three compiles of aws-sdk-go-v2/service/ec2
// passed a 9g slot (the kernel killed the compiler, infra-live #408). The package's test binary
// is built once first, and the shards start on its cache.
func TestTheGateBuildsAPackageOnceBeforeItsShards(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("infra/tests/unit/testdata/ci-shards.tsv", "0\tTestPasses\t1.00\n1\tTestPasses\t1.00\n")
	real, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	writeStub(t, bin, "go", "echo \"start $*\" >> "+calls+"\n\""+real+"\" \"$@\"; rc=$?\necho \"end $*\" >> "+calls+"\nexit $rc\n")
	if out, code := g.commit().job("infra-unit", "PATH="+bin+":"+os.Getenv("PATH")); code != 0 {
		t.Fatalf("gate-job.sh infra-unit exited %d:\n%s", code, out)
	}
	b, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.Contains(l, " test ") || strings.HasPrefix(l, "start test") || strings.HasPrefix(l, "end test") {
			lines = append(lines, l)
		}
	}
	if len(lines) < 6 || lines[0] != "start test -count=1 -run ^$ ./unit/" || lines[1] != "end test -count=1 -run ^$ ./unit/" {
		t.Errorf("the package was not built once, alone, before its shards' go test; go test calls:\n%s", strings.Join(lines, "\n"))
	}
}

// ci.yml's changelog-fragments job runs before a merge into develop: the gate runs the same
// check of the head against its base, without a heavy-run slot, and a fragment without the
// issue it closes, `(#N)`, is RED.
func TestTheGateChecksTheChangelogFragments(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(repoRoot(), ".github", "scripts", "changelog_fragments.py"))
	if err != nil {
		t.Fatal(err)
	}
	repo := newGateTree(t, gateUnitPasses)
	repo.write(".github/scripts/changelog_fragments.py", string(script))
	repo.write("CHANGELOG.md", "# Changelog\n\n## [Unreleased]\n\n## [0.1.0] - 2026-01-01\n\n### Added\n\n- The first release. (#1)\n")
	repo.commit()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo.dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	base := git("rev-parse", "HEAD")
	commit := func(fragment string) string {
		t.Helper()
		repo.write("changelog.d/gate.fixed.md", fragment)
		git("add", "-A")
		git("-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "fragment")
		return git("rev-parse", "HEAD")
	}
	run := func(head string) (string, int) {
		return exitOf(t, exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-changelog.sh"), repo.dir, head, base))
	}
	if out, code := run(commit("The gate checks the fragments. (#1953)\n")); code != 0 {
		t.Errorf("gate-changelog.sh exited %d on a fragment that names its issue, want 0:\n%s", code, out)
	}
	if out, code := run(commit("The gate checks the fragments.\n")); code == 0 || !strings.Contains(out, "(#123)") {
		t.Errorf("gate-changelog.sh exited %d on a fragment without (#N), want an error that says so:\n%s", code, out)
	}
}

// ci.yml's ops and secrets shards check out the pull request with its history and read commits:
// the ops part runs both suites on a tree put on the gate's base with the whole history, and the
// operators part runs build and operators.
func TestTheGateGivesOpsTheWholeHistoryOfTheBase(t *testing.T) {
	_, manifest, out, code := dispatchPart(t, t.TempDir(), t.TempDir(), "ops")
	if code != 0 {
		t.Fatalf("gate-dispatch.sh exited %d:\n%s", code, out)
	}
	base := strings.Repeat("3", 40)
	for _, want := range []string{"HEAVY_RUN_GIT=1 HEAVY_RUN_GIT_DEPTH=0 HEAVY_RUN_GIT_BASE=" + base, "GATE_SUITES=ops secrets", "GATE_BASE=" + base, " ops,secrets"} {
		if !strings.Contains(manifest, want) {
			t.Errorf("the ops part was not dispatched with %q:\n%s", want, manifest)
		}
	}
	_, manifest, out, code = dispatchPart(t, t.TempDir(), t.TempDir(), "operators")
	if code != 0 || !strings.Contains(manifest, "GATE_SUITES=build operators mutants") || strings.Contains(manifest, "HEAVY_RUN_GIT_DEPTH=0") {
		t.Errorf("the operators part was not dispatched as build and operators on develop's tip (exit %d):\n%s\n%s", code, manifest, out)
	}
}

// The operators part and the database shards never take a slot of fewer than 5 CPUs: on a 2 CPU
// slot of the ops host their go tests passed their timeouts where a runner slot passes them, so
// the verdict would depend on the slot the part drew. The other parts take any slot.
func TestTheGateGivesTheOperatorsAndDatabasePartsAFloorOfFiveCPUs(t *testing.T) {
	for part, floor := range map[string]string{"operators": "5", "affected-operators": "5", "api-db-0": "5", "api-db-4": "5", "pkg": "", "ops": "", "affected-api": ""} {
		_, manifest, out, code := dispatchPart(t, t.TempDir(), t.TempDir(), part)
		if code != 0 {
			t.Fatalf("gate-dispatch.sh %s exited %d:\n%s", part, code, out)
		}
		if want := "HEAVY_RUN_MIN_CPUS=" + floor + " "; !strings.Contains(manifest, want) {
			t.Errorf("the %s part was not dispatched with %q:\n%s", part, want, manifest)
		}
	}
}

// A floor the gate is asked for (HEAVY_RUN_MIN_CPUS in the environment of heavy-gate.sh start,
// #1996) reaches every part, so a loaded ops host cannot hand a part a 2 CPU slot. It never lowers
// the floor a part has of its own.
func TestTheGateRaisesEveryPartToTheFloorItIsAskedFor(t *testing.T) {
	for _, tc := range []struct{ part, extra, want string }{
		{"infra-unit", "HEAVY_RUN_MIN_CPUS=5", "5"},
		{"pkg", "HEAVY_RUN_MIN_CPUS=4", "4"},
		{"operators", "HEAVY_RUN_MIN_CPUS=3", "5"},
		{"operators", "HEAVY_RUN_MIN_CPUS=8", "8"},
		{"api-db-0", "HEAVY_RUN_DOCKER=1 HEAVY_RUN_MIN_CPUS=6", "6"},
	} {
		_, manifest, out, code := dispatchPartWith(t, t.TempDir(), t.TempDir(), tc.part, tc.extra)
		if code != 0 {
			t.Fatalf("gate-dispatch.sh %s with %q exited %d:\n%s", tc.part, tc.extra, code, out)
		}
		if want := "HEAVY_RUN_MIN_CPUS=" + tc.want + " "; !strings.Contains(manifest, want) {
			t.Errorf("the %s part, asked for %q, was not dispatched with %q:\n%s", tc.part, tc.extra, want, manifest)
		}
	}
}

// A suite that cannot start (here the operators module is missing) ran nothing: GATE-BLIND.
func TestTheGateStopsWhenASuiteCannotStart(t *testing.T) {
	out, code := newGateTree(t, gateUnitPasses).commit().job("operators")
	assertBlind(t, out, code, "the operators module is missing")
}

// A part's job may run several suites: each reaches the side's directory under its own name.
func TestTheGateCollectsEverySuiteOfAPart(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"gate.done": "rc=0\n", "ops.fails": "--- FAIL: TestOps\n", "ops.blind": "", "secrets.fails": "", "secrets.blind": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	side, out, code := collect(t, "ops "+dir+" "+gateJobOut(t, true)+" - ops,secrets")
	if code != 0 {
		t.Fatalf("gate-collect.sh exited %d:\n%s", code, out)
	}
	for _, name := range []string{"gate.done", "ops.fails", "secrets.fails"} {
		if _, err := os.Stat(filepath.Join(side, name)); err != nil {
			t.Errorf("the side has no %s: %v\n%s", name, err, out)
		}
	}
	if fails, _ := os.ReadFile(filepath.Join(side, "ops.fails")); !strings.Contains(string(fails), "TestOps") {
		t.Errorf("ops.fails lost the failure: %q", fails)
	}
}

// TestRealTreeIsAdjudicated reads its base only on a pull request or a merge group and refuses a
// base on any other event: the secrets suite runs as the pull request it stands for, with the
// gate's base.
func TestTheGateScansSecretsAsAPullRequestOnItsBase(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("cmd/loop-runtime-ops/go.mod", "module github.com/getloopscale/loop-runtime/cmd/loop-runtime-ops\n\ngo 1.26\n")
	g.write("cmd/loop-runtime-ops/internal/quality/trufflehogscan/scan_test.go", `package trufflehogscan

import (
	"os"
	"testing"
)

func TestScanSeesAPullRequest(t *testing.T) {
	if os.Getenv("GITHUB_EVENT_NAME") != "pull_request" || os.Getenv("SECRET_SCAN_SINCE") != "`+strings.Repeat("4", 40)+`" {
		t.Fatalf("event %q, base %q", os.Getenv("GITHUB_EVENT_NAME"), os.Getenv("SECRET_SCAN_SINCE"))
	}
}
`)
	out, code := g.commit().job("secrets", "GATE_BASE="+strings.Repeat("4", 40))
	fails, _ := os.ReadFile(filepath.Join(g.dir, "secrets.fails"))
	if code != 0 || len(strings.TrimSpace(string(fails))) != 0 {
		t.Errorf("the secrets suite did not run as a pull request on the gate's base (exit %d): %s\n%s", code, fails, out)
	}
}

// gateSide writes a side's directory as gate-collect.sh leaves it: gate.done and, for each suite,
// its failures and an empty blind file.
func gateSide(t *testing.T, fails map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"gate.done": "rc=0\n"}
	for suite, lines := range fails {
		files[suite+".fails"], files[suite+".blind"] = lines, ""
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A base whose CI gate passed on GitHub ran every suite green there: a failure the gate sees on
// both sides is the gate's environment, never the change, and is GATE-BLIND with the test's name.
// A base without a green CI gate keeps the comparison: what it fails, the head may fail too.
func TestTheGateIsBlindOnAFailureBothSidesShareOverABaseCIPassed(t *testing.T) {
	shared := "--- FAIL: TestRealTreeIsAdjudicated\nFAIL\tgithub.com/getloopscale/loop-runtime/cmd/loop-runtime-ops/internal/quality/trufflehogscan\n"
	head := gateSide(t, map[string]string{"secrets": shared, "pkg": ""})
	base := gateSide(t, map[string]string{"secrets": shared, "pkg": ""})
	run := func(baseCI string) (string, int) {
		cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-verdict.sh"), head, base)
		cmd.Env = append(os.Environ(), "GATE_BASE_CI="+baseCI)
		return exitOf(t, cmd)
	}
	if out, code := run("green"); code != 1 || !strings.Contains(out, "GATE-BLIND") || !strings.Contains(out, "TestRealTreeIsAdjudicated") || !strings.Contains(out, "VERDICT RED") {
		t.Errorf("gate-verdict.sh exited %d on a failure both sides share over a base whose CI passed, want 1 with GATE-BLIND naming the test:\n%s", code, out)
	}
	if out, code := run("not-green"); code != 0 || !strings.Contains(out, "VERDICT GREEN") {
		t.Errorf("gate-verdict.sh exited %d on a failure both sides share over a base without a green CI, want 0:\n%s", code, out)
	}
	if out, code := run(""); code != 2 || !strings.Contains(out, "GATE_BASE_CI") {
		t.Errorf("gate-verdict.sh exited %d without GATE_BASE_CI, want 2 naming it:\n%s", code, out)
	}
}

// gate-base-ci.sh reads the base's CI gate check on GitHub: green only on a completed success.
func TestTheGateReadsTheCIGateOfItsBase(t *testing.T) {
	for _, tc := range []struct {
		name, runs, want string
		code             int
	}{
		{"success", "completed\tsuccess\n", "green", 0},
		{"failure", "completed\tfailure\n", "not-green", 0},
		{"running", "in_progress\t\n", "not-green", 0},
		{"none", "", "not-green", 0},
		{"one success among failures", "completed\tfailure\ncompleted\tsuccess\n", "green", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			gh := "#!/bin/sh\ncase \"$*\" in *commits/" + strings.Repeat("5", 40) + "/check-runs?check_name=CI%20gate*) printf '" + strings.ReplaceAll(tc.runs, "\n", "\\n") + "' ;; *) echo \"unexpected: $*\" >&2; exit 9 ;; esac\n"
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-base-ci.sh"), strings.Repeat("5", 40))
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			out, code := exitOf(t, cmd)
			if code != tc.code || strings.TrimSpace(out) != tc.want {
				t.Errorf("gate-base-ci.sh = %q, exit %d; want %q, exit %d", out, code, tc.want, tc.code)
			}
		})
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho 'HTTP 502' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-base-ci.sh"), strings.Repeat("5", 40))
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, code := exitOf(t, cmd); code == 0 || strings.Contains(out, "green") {
		t.Errorf("gate-base-ci.sh exited %d when GitHub did not answer, want an error and no verdict:\n%s", code, out)
	}
}

// The database suite runs as three jobs, one per MUTATIONTEST_SHARD of the integration tests,
// each with a PostgreSQL of its own: the side compares them as one suite, api-db, and waits for
// all three.
func TestTheGateCollectsTheDatabaseShardsAsOneSuite(t *testing.T) {
	shards := map[string]string{"api-db-0": "--- FAIL: step migrations\n", "api-db-1": "", "api-db-4": "--- FAIL: step integration, workflow run guard mutants 3/4\n"}
	var lines []string
	for part, fails := range shards {
		dir := gateSide(t, map[string]string{part: fails})
		lines = append(lines, part+" "+dir+" - -")
	}
	side, out, code := collect(t, lines...)
	if code != 0 {
		t.Fatalf("gate-collect.sh exited %d:\n%s", code, out)
	}
	got, err := os.ReadFile(filepath.Join(side, "api-db.fails"))
	if err != nil {
		t.Fatalf("the side has no api-db suite: %v\n%s", err, out)
	}
	for _, want := range []string{"step migrations", "step integration, workflow run guard mutants 3/4"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("api-db.fails lost %q: %q", want, got)
		}
	}
	if _, err := os.Stat(filepath.Join(side, "api-db-1.fails")); err == nil {
		t.Errorf("the side kept api-db-1 as a suite of its own, beside api-db")
	}
	unfinished := t.TempDir()
	side, _, _ = collect(t, lines[0], lines[1], "api-db-4 "+unfinished+" - -")
	if _, err := os.Stat(filepath.Join(side, "gate.done")); err == nil {
		t.Errorf("the side is complete while a database shard did not run to the end")
	}
}

// Each database shard runs its third of the mutants alone; the first also runs the steps that
// run once (schema, posture, the other integration tests, the database tests and GitOps).
func TestTheGateRefusesADatabaseShardItDoesNotKnow(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).commit()
	out, code := g.job("api-db-5", gateDaemon(t))
	assertBlind(t, out, code, "api-db-5 is not a shard of five")
}

// startSides runs heavy-gate.sh start on a tree with stand-ins for ssh, rsync and gh, with env
// added to its environment, and returns the heavy-run settings each side was dispatched with:
// "<side> <settings>" per line, as gate-dispatch.sh received them.
func startSides(t *testing.T, env ...string) (string, string, int) {
	t.Helper()
	g := newGateTree(t, gateUnitPasses).commit()
	origin := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "--bare", origin},
		{"-C", g.dir, "remote", "add", "origin", origin},
		{"-C", g.dir, "push", "-q", "origin", "HEAD:refs/heads/develop"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	bin := t.TempDir()
	sides := filepath.Join(t.TempDir(), "sides")
	// ssh <host> bash -s -- <name> <side> <image> <cache> <read-cache> <env> <base> <part>...
	// is gate-dispatch.sh; every other ssh reads its input and answers nothing. Like the real
	// ssh, the stand-in joins its arguments into one command line and the remote shell splits it
	// again, so an argument with a space reaches gate-dispatch.sh whole only when it was quoted.
	stands := map[string]string{
		"ssh":   "#!/bin/sh\ncat > /dev/null\nshift\ncase \"$*\" in \"bash -s -- \"*) eval \"set -- $*\"; echo \"$5 $9\" >> " + sides + " ;; esac\n",
		"rsync": "#!/bin/sh\nexit 0\n",
		"gh":    "#!/bin/sh\nexit 0\n",
	}
	for name, body := range stands {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "heavy-gate.sh"), "start", "--full", "g", g.dir, "HEAD", "HEAD", "infra api")
	cmd.Env = append(append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "HEAVY_RUN_MIN_CPUS="), env...)
	out, code := exitOf(t, cmd)
	got, _ := os.ReadFile(sides)
	return string(got), out, code
}

// HEAVY_RUN_MIN_CPUS in the environment of heavy-gate.sh start reaches the jobs of every side,
// the Docker side beside its own setting (#1996). Without it, each side gets the settings it
// always had.
func TestTheGatePassesTheFloorOfItsEnvironmentToEverySide(t *testing.T) {
	got, out, code := startSides(t, "HEAVY_RUN_MIN_CPUS=5")
	want := "head HEAVY_RUN_MIN_CPUS=5\nbase HEAVY_RUN_MIN_CPUS=5\ndocker HEAVY_RUN_DOCKER=1 HEAVY_RUN_MIN_CPUS=5\n"
	if code != 0 || got != want {
		t.Fatalf("heavy-gate.sh start with HEAVY_RUN_MIN_CPUS=5 exited %d and dispatched\n%s\nwant\n%s\n%s", code, got, want, out)
	}
	got, out, code = startSides(t)
	want = "head -\nbase -\ndocker HEAVY_RUN_DOCKER=1\n"
	if code != 0 || got != want {
		t.Fatalf("heavy-gate.sh start with no floor exited %d and dispatched\n%s\nwant\n%s\n%s", code, got, want, out)
	}
}

// A floor that is not a whole number of CPUs stops the gate before anything is dispatched: a
// typo must not run the gate on whatever slot comes.
func TestTheGateRefusesAFloorThatIsNotANumberOfCPUs(t *testing.T) {
	for _, floor := range []string{"five", "0", "-2", "5 HEAVY_RUN_DOCKER=1"} {
		got, out, code := startSides(t, "HEAVY_RUN_MIN_CPUS="+floor)
		if code == 0 || got != "" || !strings.Contains(out, "HEAVY_RUN_MIN_CPUS") {
			t.Errorf("heavy-gate.sh start with HEAVY_RUN_MIN_CPUS=%q exited %d and dispatched %q:\n%s", floor, code, got, out)
		}
	}
}

// The chart tests download no chart (#2006): the charts part fetches the locked packages first,
// as ci.yml does, into the cache the tests read, and a fetch that fails fails the part.
func TestTheGateFetchesTheLockedChartsBeforeTheChartTests(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).withChartFetch().commit()
	if out, code := g.job("infra-charts-0"); code != 0 {
		t.Fatalf("gate-job.sh infra-charts-0 exited %d:\n%s", code, out)
	}
	calls, err := os.ReadFile(filepath.Join(g.dir, "fetch-calls"))
	if want := "fetch " + filepath.Join(g.dir, ".chart-cache") + "\n"; err != nil || string(calls) != want {
		t.Errorf("chart-mirror.sh was called with %q (%v), want %q", calls, err, want)
	}

	failing := newGateTree(t, gateUnitPasses).withChartFetch().commit()
	failing.job("infra-charts-0", "FIXTURE_FETCH_FAILS=1")
	fails, err := os.ReadFile(filepath.Join(failing.dir, "infra-charts-0.fails"))
	if err != nil || !strings.Contains(string(fails), "chart-mirror.sh fetch") {
		t.Errorf("a failed fetch is not among the part's failures (%v):\n%s", err, fails)
	}
}

// The Docker tests of the charts package read the fetched charts as its shards do.
func TestTheGateFetchesTheLockedChartsBeforeTheChartDockerTests(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).withChartFetch().commit()
	if out, code := g.job("infra-docker", "FIXTURE_DAEMON=1", gateDaemon(t)); code != 0 {
		t.Fatalf("gate-job.sh infra-docker exited %d:\n%s", code, out)
	}
	calls, err := os.ReadFile(filepath.Join(g.dir, "fetch-calls"))
	if want := "fetch " + filepath.Join(g.dir, ".chart-cache") + "\n"; err != nil || string(calls) != want {
		t.Errorf("chart-mirror.sh was called with %q (%v), want %q", calls, err, want)
	}

	failing := newGateTree(t, gateUnitPasses).withChartFetch().commit()
	failing.job("infra-docker", "FIXTURE_DAEMON=1", gateDaemon(t), "FIXTURE_FETCH_FAILS=1")
	fails, err := os.ReadFile(filepath.Join(failing.dir, "infra-docker.fails"))
	if err != nil || !strings.Contains(string(fails), "chart-mirror.sh fetch") {
		t.Errorf("a failed fetch is not among the Docker job's failures (%v):\n%s", err, fails)
	}
}

// The unit shards read no chart, and fetch none.
func TestTheGateFetchesNoChartForTheUnitTests(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).commit()
	if out, code := g.job("infra-unit-0"); code != 0 {
		t.Fatalf("gate-job.sh infra-unit-0 exited %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(g.dir, "fetch-calls")); err == nil {
		t.Error("the unit shard fetched the charts")
	}
}

// The base side runs this gate-job.sh too: a base whose chart-mirror.sh has no fetch command
// renders its charts as its own CI did, and its chart shards are not failed for the fetch.
func TestTheGateFetchesNoChartOnABaseOlderThanTheFetch(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("infra/staging/chart-mirror.sh", "case \"$1\" in\n  push) echo \"$*\" >> \""+filepath.Join(g.dir, "fetch-calls")+"\" ;;\n  *) exit 1 ;;\nesac\n")
	if out, code := g.commit().job("infra-charts-0"); code != 0 {
		t.Fatalf("gate-job.sh infra-charts-0 exited %d:\n%s", code, out)
	}
	if fails, _ := os.ReadFile(filepath.Join(g.dir, "infra-charts-0.fails")); strings.Contains(string(fails), "chart-mirror.sh") {
		t.Errorf("the base was failed for a fetch it does not have:\n%s", fails)
	}
}

// ci.yml runs the chart shards without the network (#2006), and so does the gate: each chart
// shard's go test and the charts Docker tests run under without_network.sh, and a unit shard's
// go test does not.
func TestTheGateRunsTheChartShardsWithoutTheNetwork(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).withChartFetch()
	g.write(".github/scripts/without_network.sh", "echo \"$*\" >> \""+filepath.Join(g.dir, "blocked-calls")+"\"\nexec \"$@\"\n")
	// The chart parts fetch the operators module's modules before the block, as ci.yml does.
	g.write("operators/go.mod", "module github.com/getloopscale/loop-runtime/operators\n\ngo 1.26\n")
	g.commit()
	for _, part := range []string{"infra-charts-0", "infra-unit-0"} {
		if out, code := g.job(part); code != 0 {
			t.Fatalf("gate-job.sh %s exited %d:\n%s", part, code, out)
		}
	}
	if out, code := g.job("infra-docker", "FIXTURE_DAEMON=1", gateDaemon(t)); code != 0 {
		t.Fatalf("gate-job.sh infra-docker exited %d:\n%s", code, out)
	}
	calls, err := os.ReadFile(filepath.Join(g.dir, "blocked-calls"))
	if err != nil {
		t.Fatalf("no shard ran under without_network.sh: %v", err)
	}
	if strings.Count(string(calls), "./charts/") != 2 {
		t.Errorf("the chart shard and the charts Docker tests did not both run under without_network.sh:\n%s", calls)
	}
	if strings.Contains(string(calls), "./unit/") {
		t.Errorf("a unit shard ran under without_network.sh:\n%s", calls)
	}
}
