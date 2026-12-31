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
)

// The fast heavy-run gate, the default of heavy-gate.sh start, builds and vets every module and
// tests what the head can break: the packages it changes and their importers in any module of
// the workspace (affected_packages.py fast), the infra suites when a path they read changes, and
// cmd/loop-runtime-ops always. It runs no mutants, no TLC and no base side; the merge queue and
// the nightly run do. These tests hold the plan, the parts it starts and its verdict.

// fastPlan commits files over the affected fixture and returns the plan of the fast gate for the
// files the commit changed: each part with its arguments, and the reasons it printed.
func fastPlan(t *testing.T, r *affectedRepo, files map[string]string) (map[string][]string, string) {
	t.Helper()
	r.write(files)
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "change")
	changed := filepath.Join(t.TempDir(), "changed")
	if err := os.WriteFile(changed, []byte(r.git("diff", "--name-only", r.base, "HEAD")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := r.script("fast", changed)
	plan := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		fields := strings.Fields(line)
		if _, dup := plan[fields[0]]; dup {
			t.Fatalf("the plan names %s twice:\n%s", fields[0], out)
		}
		plan[fields[0]] = fields[1:]
	}
	return plan, out
}

func partNames(plan map[string][]string) []string {
	var names []string
	for name := range plan {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// A Go change tests its package and what imports it, from code or tests, in every module. The
// tests that read files outside their own directory run when what they read changed
// (TestTheFastGateSelectsAReaderWhenWhatItReadsChanges). Nothing outside Go changed, so the infra
// suites do not run; build and ops always do.
func TestTheFastGateTestsTheChangedPackagesAndTheirImporters(t *testing.T) {
	plan, out := fastPlan(t, newAffectedRepo(t), map[string]string{"m/x/x.go": "package x\n\nfunc X() int { return 2 }\n"})
	if got, want := partNames(plan), []string{"affected-m", "affected-n", "build", "ops"}; !slices.Equal(got, want) {
		t.Fatalf("parts %v, want %v:\n%s", got, want, out)
	}
	if got, want := plan["affected-m"], []string{"m", "./x/", "./y/", "./z/"}; !slices.Equal(got, want) {
		t.Errorf("affected-m %v, want %v:\n%s", got, want, out)
	}
	if got, want := plan["affected-n"], []string{"n", "./a/"}; !slices.Equal(got, want) {
		t.Errorf("affected-n %v, want %v:\n%s", got, want, out)
	}
}

// A test that reads a file outside its directory, by a "../" literal or by filepath.Join("..",
// ...), runs when a file under the path it names changed, and not for a change elsewhere. One
// whose path the gate cannot resolve (repoRoot, runtime.Caller, a Join with a variable after
// "..") runs whatever changed.
func TestTheFastGateSelectsAReaderWhenWhatItReadsChanges(t *testing.T) {
	readers := func(t *testing.T) *affectedRepo {
		r := newAffectedRepo(t)
		r.write(map[string]string{
			"m/j/j.go":      "package j\n",
			"m/j/j_test.go": "package j\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\nfunc TestJ(t *testing.T) { _, _ = os.ReadFile(filepath.Join(\"..\", \"x\", \"testdata\", \"in\")) }\n",
			"m/q/q.go":      "package q\n",
			"m/q/q_test.go": "package q\n\nimport \"testing\"\n\nfunc repoRoot() string { return \"\" }\n\nfunc TestQ(t *testing.T) { _ = repoRoot() }\n",
			"m/v/v.go":      "package v\n",
			"m/v/v_test.go": "package v\n\nimport (\n\t\"os\"\n\t\"path/filepath\"\n\t\"testing\"\n)\n\nfunc TestV(t *testing.T) { name := \"x\"; _, _ = os.ReadFile(filepath.Join(\"..\", name)) }\n",
		})
		r.git("add", "-A")
		r.git("commit", "-q", "-m", "readers")
		r.base = r.git("rev-parse", "HEAD")
		return r
	}
	plan, out := fastPlan(t, readers(t), map[string]string{"m/x/testdata/in": "other\n"})
	for _, want := range []string{"./j/", "./q/", "./v/"} {
		if !slices.Contains(plan["affected-m"], want) {
			t.Errorf("a change to m/x/testdata/in: affected-m %v, want %s among them:\n%s", plan["affected-m"], want, out)
		}
	}
	if slices.Contains(plan["affected-m"], "./r/") {
		t.Errorf("a change to m/x/testdata/in selects m/r, which reads m/testdata.txt:\n%s", out)
	}
	plan, out = fastPlan(t, readers(t), map[string]string{"m/w/w.go": "package w\n\nfunc W() int { return 5 }\n"})
	if got := plan["affected-m"]; slices.Contains(got, "./j/") || slices.Contains(got, "./r/") || !slices.Contains(got, "./q/") || !slices.Contains(got, "./v/") {
		t.Errorf("a change to m/w: affected-m %v, want m/q and m/v (paths it cannot resolve) and not m/j or m/r:\n%s", got, out)
	}
	plan, out = fastPlan(t, readers(t), map[string]string{"m/testdata.txt": "read by r\n"})
	// m/testdata.txt is in no package of m either, so the whole module runs, m/r with it.
	if got := plan["affected-m"]; !slices.Contains(got, "./r/") && !slices.Equal(got, []string{"m", "./..."}) {
		t.Errorf("a change to m/testdata.txt: affected-m %v, want m/r, whose test reads it:\n%s", got, out)
	}
}

// A package whose every file is behind a build tag (kind, envtest) has no test go test runs
// without the tag: the plan leaves it to the CI job that sets the tag, as --full's go test ./...
// does, instead of a part that fails with [setup failed].
func TestTheFastGateLeavesATagOnlyPackageToItsJob(t *testing.T) {
	plan, out := fastPlan(t, newAffectedRepo(t), map[string]string{
		"m/k/k_test.go": "//go:build kind\n\npackage k\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/x\"\n)\n\nfunc TestK(t *testing.T) { _ = x.X() }\n",
		"m/x/x.go":      "package x\n\nfunc X() int { return 2 }\n",
	})
	if slices.Contains(plan["affected-m"], "./k/") {
		t.Errorf("affected-m %v lists m/k, which has no file without the kind tag:\n%s", plan["affected-m"], out)
	}
}

// No change passes the fast gate untested: a path inside a module that no package holds, or a
// Go file in no package go list knows, runs the whole suite of that module, and nothing else of
// the module's packages is guessed.
func TestTheFastGateRunsTheWholeModuleOfAPathNoRuleMaps(t *testing.T) {
	cases := map[string]map[string]string{
		"a file no package holds":  {"m/openapi/spec.yaml": "openapi: 3.1.0\n"},
		"a Go file in no package":  {"m/x/testdata/gen.go": "package main\n"},
		"a file at the module top": {"m/Dockerfile": "FROM scratch\n"},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			plan, out := fastPlan(t, newAffectedRepo(t), change)
			if got := plan["affected-m"]; !slices.Equal(got, []string{"m", "./..."}) {
				t.Errorf("affected-m %v, want the whole module [m ./...]:\n%s", got, out)
			}
			if !strings.Contains(out, "# ") {
				t.Errorf("the plan gives no reason for the whole module:\n%s", out)
			}
		})
	}
}

// The infra suites read charts, Helm values, scripts, workflows and the files of every module,
// so any file outside Go starts them, and so does a Go file one of their tests names. A Go
// change no infra test names does not.
func TestTheFastGateRunsTheInfraSuitesWhenTheirPathsChange(t *testing.T) {
	named := map[string]string{
		"m/w/w.go": "package w\n\nfunc W() int { return 5 }\n",
	}
	cases := []struct {
		name   string
		change map[string]string
		infra  bool
	}{
		{"a chart", map[string]string{"charts/c/values": "a: 2\n"}, true},
		{"a file of a module outside Go", map[string]string{"m/x/testdata/in": "other\n"}, true},
		{"a Go file an infra test names", named, true},
		{"a Go file no infra test names", map[string]string{"m/x/x.go": "package x\n\nfunc X() int { return 2 }\n"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newAffectedRepo(t)
			r.write(map[string]string{"infra/tests/unit/reads_test.go": "package unit\n\nconst read = \"m/w/w.go\"\n"})
			r.git("add", "-A")
			r.git("commit", "-q", "-m", "an infra test that names m/w/w.go")
			r.base = r.git("rev-parse", "HEAD")
			plan, out := fastPlan(t, r, c.change)
			if _, got := plan["infra"]; got != c.infra {
				t.Errorf("infra in the plan: %v, want %v:\n%s", got, c.infra, out)
			}
		})
	}
}

// What changes how everything is built or tested runs every module whole and the infra suites.
func TestTheFastGateRunsEverythingOnAChangeToTheBuild(t *testing.T) {
	for name, change := range map[string]map[string]string{
		"a go.mod":   {"m/go.mod": "module example.com/m\n\ngo 1.22\n\n// changed\n"},
		"a workflow": {".github/workflows/ci.yml": "name: CI\n"},
		"a tool pin": {"infra/tools/tools.lock": "helm\t1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			plan, out := fastPlan(t, newAffectedRepo(t), change)
			for _, part := range []string{"affected-m", "affected-n"} {
				if got := plan[part]; len(got) != 2 || got[1] != "./..." {
					t.Errorf("%s %v, want the whole module:\n%s", part, got, out)
				}
			}
			if _, ok := plan["infra"]; !ok {
				t.Errorf("no infra in the plan:\n%s", out)
			}
		})
	}
}

// The database suite (ci.yml's tenant-isolation, without its mutants) runs when the head can
// break what it tests: the integration tests, the database packages, or the api module whole.
func TestTheFastGateRunsTheDatabaseSuiteWhenTheHeadReachesIt(t *testing.T) {
	r := &affectedRepo{t: t, dir: t.TempDir()}
	r.write(map[string]string{
		"go.work":                          "go 1.22\n\nuse ./api\n",
		"api/go.mod":                       "module example.com/api\n\ngo 1.22\n",
		"api/internal/db/db.go":            "package db\n\nfunc Open() int { return 1 }\n",
		"api/internal/db/migrations/1.sql": "SELECT 1;\n",
		"api/internal/web/web.go":          "package web\n",
		"api/tests/integration/i_test.go":  "package integration\n\nimport (\n\t\"testing\"\n\n\t\"example.com/api/internal/db\"\n)\n\nfunc TestI(t *testing.T) { _ = db.Open() }\n",
	})
	r.git("init", "-q", "-b", "develop")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "start")
	r.base = r.git("rev-parse", "HEAD")
	plan, out := fastPlan(t, r, map[string]string{"api/internal/db/migrations/2.sql": "SELECT 2;\n"})
	if _, ok := plan["api-db"]; !ok {
		t.Errorf("a migration does not start the database suite:\n%s", out)
	}
	r.base = r.git("rev-parse", "HEAD")
	plan, out = fastPlan(t, r, map[string]string{"api/internal/web/web.go": "package web\n\nconst Name = \"web\"\n"})
	if _, ok := plan["api-db"]; ok {
		t.Errorf("a package the database suite does not reach starts it:\n%s", out)
	}
}

// The affected suite of a module tests the packages the plan lists, without the mutants, which
// the merge queue and the nightly run run.
func TestTheFastGateRunsTheListedPackagesWithoutTheirMutants(t *testing.T) {
	g := newGateTree(t, gateUnitPasses)
	g.write("operators/go.mod", "module github.com/getloopscale/loop-runtime/operators\n\ngo 1.26\n")
	g.write("operators/internal/guard/guard_test.go", "package guard\n\nimport \"testing\"\n\nfunc TestGuardHolds(t *testing.T) {}\n\nfunc TestMutationsAreCaught(t *testing.T) { t.Fatal(\"the mutants ran\") }\n")
	g.write("operators/internal/other/other_test.go", "package other\n\nimport \"testing\"\n\nfunc TestOther(t *testing.T) { t.Fatal(\"a package the plan does not list ran\") }\n")
	g.write("node_modules/.gate-affected-parts", "affected-operators operators ./internal/guard/\n")
	g.commit()
	out, code := g.job("affected-operators")
	if code != 0 {
		t.Fatalf("gate-job.sh exited %d:\n%s", code, out)
	}
	log, _ := os.ReadFile(filepath.Join(g.dir, "affected-operators.log"))
	fails, _ := os.ReadFile(filepath.Join(g.dir, "affected-operators.fails"))
	if len(fails) != 0 || !strings.Contains(string(log), "ok") {
		t.Errorf("affected-operators failed %q, want the guard package alone to pass:\n%s", fails, log)
	}
}

// A part the plan does not list is GATE-BLIND, never a pass over nothing.
func TestTheFastGateIsBlindOnAnAffectedPartItHasNoListFor(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).commit()
	out, code := g.job("affected-api")
	assertBlind(t, out, code, "the plan lists no affected-api")
}

// The fast verdict reads the head alone: any failure, any blind line and any failure of the
// Docker job is RED, and GREEN names what the fast gate did not run.
func TestTheFastVerdictReadsTheHeadAlone(t *testing.T) {
	side := func(suites map[string]string) string {
		dir := t.TempDir()
		for s, fails := range suites {
			for ext, body := range map[string]string{".fails": fails, ".blind": "", ".deferred": ""} {
				if err := os.WriteFile(filepath.Join(dir, s+ext), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "gate.done"), []byte("rc=0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	run := func(dirs ...string) (string, int) {
		cmd := exec.Command("bash", append([]string{filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "gate-verdict.sh"), "--head-only"}, dirs...)...)
		return exitOf(t, cmd)
	}
	clean := side(map[string]string{"build": "", "ops": "", "affected-api": ""})
	if out, code := run(clean); code != 0 || !strings.Contains(out, "VERDICT GREEN") || !strings.Contains(out, "mutants") {
		t.Errorf("a clean head exited %d, want GREEN naming the mutants it left to the queue:\n%s", code, out)
	}
	failing := side(map[string]string{"build": "", "affected-api": "--- FAIL: TestRoutes\n"})
	if out, code := run(failing); code != 1 || !strings.Contains(out, "TestRoutes") {
		t.Errorf("a head failure exited %d, want RED naming it:\n%s", code, out)
	}
	infra := side(map[string]string{"build": "", "infra": ""})
	if out, code := run(infra); code != 1 || !strings.Contains(out, "infra-docker") {
		t.Errorf("infra without its Docker job exited %d, want RED:\n%s", code, out)
	}
	docker := side(map[string]string{"infra-docker": "", "api-db": "--- FAIL: TestRLS\n"})
	if out, code := run(infra, docker); code != 1 || !strings.Contains(out, "TestRLS") {
		t.Errorf("a failure of the Docker job exited %d, want RED naming it:\n%s", code, out)
	}
	blind := side(map[string]string{"build": ""})
	if err := os.WriteFile(filepath.Join(blind, "build.blind"), []byte("panic: test timed out\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code := run(blind); code != 1 {
		t.Errorf("a blind head exited %d, want RED:\n%s", code, out)
	}
}

// startGate runs heavy-gate.sh start with flags over a gate tree whose head changes files
// against its base, with stand-ins for ssh, rsync and gh, and returns one line per side it
// dispatched, "<side> <part>...", in order.
func startGate(t *testing.T, files map[string]string, flags ...string) (string, string, int) {
	t.Helper()
	g := newGateTree(t, gateUnitPasses)
	g.write("go.work", "go 1.26\n\nuse ./infra/tests\n")
	g.commit()
	origin := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "--bare", origin},
		{"-C", g.dir, "remote", "add", "origin", origin},
		{"-C", g.dir, "push", "-q", "origin", "HEAD:refs/heads/develop"},
		{"-C", g.dir, "tag", "base"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	for path, content := range files {
		g.write(path, content)
	}
	for _, args := range [][]string{
		{"-C", g.dir, "add", "-A"},
		{"-C", g.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "head"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	bin := t.TempDir()
	sides := filepath.Join(t.TempDir(), "sides")
	stands := map[string]string{
		"ssh":   "#!/usr/bin/env bash\ncat > /dev/null\nshift\ncase \"$*\" in \"bash -s -- \"*) eval \"set -- $*\"; echo \"$5 ${*:11}\" >> " + sides + " ;; esac\n",
		"rsync": "#!/bin/sh\nexit 0\n",
		"gh":    "#!/bin/sh\nexit 0\n",
	}
	for name, body := range stands {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	args := append([]string{filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "heavy-gate.sh"), "start"}, flags...)
	args = append(args, "g", g.dir, "HEAD", "base")
	if slices.Contains(flags, "--full") {
		args = append(args, "infra api")
	}
	cmd := exec.Command("bash", args...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "HEAVY_RUN_MIN_CPUS=", "GOFLAGS=", "GOPROXY=off", "GOTOOLCHAIN=local")
	out, code := exitOf(t, cmd)
	got, _ := os.ReadFile(sides)
	return string(got), out, code
}

// heavy-gate.sh start is fast unless asked for --full: the head's planned parts and its Docker
// job, and no base side. --full starts every part of both sides, as before.
func TestTheFastGateStartsTheHeadAloneAndFullStartsBothSides(t *testing.T) {
	chart := map[string]string{"charts/c/values.yaml": "a: 2\n"}
	got, out, code := startGate(t, chart)
	want := "head build ops infra-unit infra-charts infra-helm infra-other\ndocker infra-docker\n"
	if code != 0 || got != want {
		t.Fatalf("heavy-gate.sh start exited %d and dispatched\n%s\nwant\n%s\n%s", code, got, want, out)
	}
	got, out, code = startGate(t, chart, "--full")
	want = "head infra-unit infra-charts infra-helm infra-other api\nbase infra-unit infra-charts infra-helm infra-other api\ndocker infra-docker api-db-0 api-db-1 api-db-2 api-db-3 api-db-4\n"
	if code != 0 || got != want {
		t.Fatalf("heavy-gate.sh start --full exited %d and dispatched\n%s\nwant\n%s\n%s", code, got, want, out)
	}
}

// The fast gate plans its parts itself: a list of parts is for --full alone.
func TestTheFastGateRefusesAListOfParts(t *testing.T) {
	g := newGateTree(t, gateUnitPasses).commit()
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra", "tools", "heavy-gate", "heavy-gate.sh"), "start", "g", g.dir, "HEAD", "HEAD", "infra api")
	if out, code := exitOf(t, cmd); code != 2 || !strings.Contains(out, "--full") {
		t.Errorf("heavy-gate.sh start with parts and no --full exited %d, want 2 naming --full:\n%s", code, out)
	}
}
