// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The staging screen pass waits for the host's memory and IO pressure, not for its load
// average (#1113). The load swung from 2 to 17 with half the CPU idle and refused a healthy
// host, while every 5xx the pass met came with memory and IO stalls.

// measuredWindow is the host's pressure at the most favourable of the gate's eleven checks
// in one validate of 2026-12-19 to 2026-12-23, and the load the old gate read. The pressure is
// the rate over five minutes of node-exporter's node_pressure_{io,memory}_waiting_seconds_total
// on the host, in percent: a stand-in for the kernel's avg300, which decays exponentially and
// was not recorded.
type measuredWindow struct {
	commit, at string
	io, memory float64
	// outcome is what the window was: "ran" (the pass ran with no 5xx), "healthy" (refused
	// by the load gate on a host with room), "saturated" (refused, with memory and IO
	// stalls) or "5xx" (the pass ran and met 5xx answers).
	outcome string
	load    float64
}

var measuredWindows = []measuredWindow{
	{"6c6e2953f", "12-19T15:13", 9.87, 1.73, "saturated", 7.7},
	{"bcf09d0f0", "12-19T17:51", 13.19, 4.10, "saturated", 8.4},
	{"fb56cff94", "12-20T00:22", 29.83, 10.47, "5xx", 78.4},
	{"dc3711cd1", "12-20T01:15", 24.54, 8.10, "saturated", 10.2},
	{"55c343335", "12-20T02:11", 28.19, 10.34, "saturated", 16.0},
	{"7d9f860ea", "12-20T11:19", 6.04, 1.26, "saturated", 7.5},
	{"dd8991ffa", "12-20T12:14", 14.69, 4.42, "saturated", 8.3},
	{"a03eb069e", "12-20T14:55", 16.06, 4.84, "saturated", 8.8},
	{"4fb7ef5db", "12-20T15:53", 17.10, 5.57, "saturated", 13.8},
	{"eaeb008d0", "12-20T16:40", 34.35, 13.17, "saturated", 23.7},
	{"0baa8ca99", "12-20T19:14", 34.70, 24.49, "saturated", 145.6},
	{"7c5396a48", "12-20T21:56", 21.82, 8.03, "5xx", 20.7},
	{"09ff36b64", "12-20T23:27", 23.82, 7.49, "saturated", 11.3},
	{"31790679a", "12-21T00:23", 22.67, 7.44, "saturated", 15.8},
	{"d9870df5d", "12-21T20:22", 21.51, 6.76, "saturated", 20.9},
	{"e05964fd9", "12-22T13:53", 14.17, 2.55, "saturated", 15.4},
	{"bc38e777a", "12-22T15:18", 14.07, 3.43, "saturated", 10.6},
	{"7ca64afd5", "12-22T21:58", 11.73, 2.68, "saturated", 27.9},
	{"ad05abbee", "12-22T23:02", 23.37, 8.00, "saturated", 24.3},
	{"42e3becf1", "12-23T00:00", 41.06, 18.67, "saturated", 44.1},
	{"aeb1cb065", "12-23T01:52", 31.58, 10.78, "saturated", 20.3},
	{"872ecea71", "12-23T02:55", 33.00, 14.95, "saturated", 27.6},
	{"0e51462f4", "12-23T04:00", 42.19, 27.82, "saturated", 116.1},
	{"b3f237b51", "12-23T05:04", 34.84, 17.22, "saturated", 33.4},
	{"7f6ef948f", "12-23T06:03", 24.02, 10.15, "saturated", 38.5},
	{"741193f71", "12-23T07:41", 0.69, 0.01, "ran", 10.2},
	{"0fa6ce189", "12-23T09:31", 0.78, 0.03, "ran", 6.5},
	{"620080da1", "12-23T10:25", 0.75, 0.01, "ran", 7.8},
	{"02d9e9bee", "12-23T11:30", 0.68, 0.02, "ran", 9.0},
	{"ed95323e4", "12-23T12:45", 0.71, 0.00, "ran", 9.2},
	{"2396d06a2", "12-23T13:41", 1.72, 0.01, "ran", 12.9},
	{"539c0e65b", "12-23T15:37", 2.22, 0.22, "healthy", 14.5},
}

// writePressure writes a /proc/pressure of the test with these avg300 values, and a loadavg
// beside it. avg10 and avg60 are 0: a quiet last minute must not hide five minutes of stalls.
func writePressure(t *testing.T, io, memory, load float64) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"io":      fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=%.2f total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n", io),
		"memory":  fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=%.2f total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n", memory),
		"cpu":     "some avg10=30.00 avg60=30.00 avg300=30.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"loadavg": fmt.Sprintf("%.2f %.2f %.2f 3/7000 1\n", load, load, load),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// stagingPressureLimits are the maximums environments/staging.sh gives the screen pass.
func stagingPressureLimits(t *testing.T) (memory, io string) {
	t.Helper()
	out, err := exec.Command("bash", "-c", `source "$1" >/dev/null; echo "${SCREENS_MAX_MEMORY_PRESSURE:-unset} ${SCREENS_MAX_IO_PRESSURE:-unset}"`,
		"bash", filepath.Join(repoRoot(), "infra/validate/environments/staging.sh")).Output()
	if err != nil {
		t.Fatalf("source environments/staging.sh: %v", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 || fields[0] == "unset" || fields[1] == "unset" {
		t.Fatalf("environments/staging.sh gives the screen pass no pressure maximums: %q", out)
	}
	return fields[0], fields[1]
}

func hostPressure(t *testing.T, dir, memory, io string) (string, int) {
	t.Helper()
	out, err := exec.Command("bash", filepath.Join(repoRoot(), "infra/validate/host-pressure.sh"), dir, memory, io).CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	default:
		t.Fatalf("run host-pressure.sh: %v", err)
		return "", -1
	}
}

// With staging's maximums, every measured window gets the answer it should have had: the
// passes of 2026-12-23 and the healthy 539c0e65b run, the 23 saturated windows and the two
// 5xx passes are refused, whatever their load.
func TestTheScreenPassGateAdmitsTheHealthyWindowsAndRefusesTheSaturatedOnes(t *testing.T) {
	memory, io := stagingPressureLimits(t)
	refused := 0
	for _, w := range measuredWindows {
		out, code := hostPressure(t, writePressure(t, w.io, w.memory, w.load), memory, io)
		want := 0
		if w.outcome == "saturated" || w.outcome == "5xx" {
			want = 1
		}
		if code != want {
			t.Errorf("%s (%s, %s, load %.1f, IO %.2f%%, memory %.2f%%): exit %d, want %d\n%s", w.commit, w.at, w.outcome, w.load, w.io, w.memory, code, want, out)
		}
		if code == 1 {
			refused++
		}
	}
	// No measured window was refused by memory alone, so one that is checks the memory maximum.
	if out, code := hostPressure(t, writePressure(t, 0.5, 3, 1), memory, io); code != 1 {
		t.Errorf("memory pressure 3%% with IO at 0.5%%: exit %d, want 1\n%s", code, out)
	}
	if refused != 25 {
		t.Errorf("the gate refused %d windows; the measured set has 23 saturated and 2 with 5xx", refused)
	}
}

// A host whose pressure cannot be read is not taken for a quiet one.
func TestTheScreenPassGateFailsWhenThePressureCannotBeRead(t *testing.T) {
	for name, body := range map[string]string{"missing": "", "no avg300": "some avg10=0.00 avg60=0.00 total=1\n"} {
		dir := writePressure(t, 0.5, 0.1, 1)
		if body == "" {
			if err := os.Remove(filepath.Join(dir, "io")); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(filepath.Join(dir, "io"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, code := hostPressure(t, dir, "2", "5"); code != 2 {
			t.Errorf("%s io file: exit %d, want 2\n%s", name, code, out)
		}
	}
}

// The maximums are strict, and a maximum that is not a percent above 0 and up to 100 is
// refused: "2%" against 19.90 compared as text and admitted it, 101 admits everything and 0
// nothing.
func TestTheScreenPassGateLimitsAreStrictNumbers(t *testing.T) {
	for _, c := range []struct {
		io, memory    float64
		maxMem, maxIO string
		want          int
	}{
		{4.99, 1.99, "2", "5", 0},
		{5.00, 0.10, "2", "5", 1},
		{0.10, 2.00, "2", "5", 1},
		{19.90, 0.10, "2", "5%", 2},
		{19.90, 0.10, "2", "5,0", 2},
		{0.10, 19.90, "2%", "5", 2},
		{0.10, 0.10, "", "5", 2},
		{0.10, 0.10, "2", "", 2},
		{99.99, 0.10, "2", "101", 2},
		{0.00, 0.00, "0", "5", 2},
		{99.99, 0.10, "2", "100", 0},
	} {
		if out, code := hostPressure(t, writePressure(t, c.io, c.memory, 1), c.maxMem, c.maxIO); code != c.want {
			t.Errorf("IO %.2f%%, memory %.2f%%, maximums %q and %q: exit %d, want %d\n%s", c.io, c.memory, c.maxMem, c.maxIO, code, c.want, out)
		}
	}
}

// pressureSequence makes each read of <dir>/io during the run see the next of contents, and
// the last one from then on, through the awk stand-in of runValidate. It returns the extra
// environment and a function that says how many reads there were.
func pressureSequence(t *testing.T, dir string, contents []string) ([]string, func() int) {
	t.Helper()
	seq := t.TempDir()
	for i, c := range contents {
		if err := os.WriteFile(filepath.Join(seq, strconv.Itoa(i+1)), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(seq, "last"), []byte(strconv.Itoa(len(contents))), 0o644); err != nil {
		t.Fatal(err)
	}
	reads := func() int {
		n, _ := strconv.Atoi(strings.TrimSpace(readOrEmpty(filepath.Join(seq, "count"))))
		return n
	}
	return []string{"PRESSURE_SEQUENCE=" + seq, "PRESSURE_SEQUENCE_TARGET=" + filepath.Join(dir, "io")}, reads
}

func ioPressure(values ...float64) []string {
	var out []string
	for _, v := range values {
		out = append(out, fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=%.2f total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=1\n", v))
	}
	return out
}

// pressureGateRun runs the staging validation up to the screen pass with the host's pressure
// of the test, a stand-in Playwright container and every sleep skipped.
func pressureGateRun(t *testing.T, pressureDir string, extraEnv ...string) (validateRun, *validateHarness) {
	t.Helper()
	double := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(double, []byte("#!/usr/bin/env bash\n"+playwrightContainer), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newValidateHarness(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("status-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(t.TempDir(), "staging-admin-password")
	if err := os.WriteFile(password, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"DEPLOY_GITHUB_API=" + h.server.URL, "DEPLOY_STATUS_TOKEN_FILE=" + token, "VALIDATE_TOKEN_CMD=seed_token",
		"VALIDATE_CHECKOUT=" + seedCheckout(t), "LOOP_RUNTIME_DOGFOOD_CONSOLE_ADMIN_PASSWORD_FILE=" + password,
		"VALIDATE_SCREENS_CMD=run_screens", "DOCKER_DOUBLE=" + double, "SLEEP_DOUBLE=yes", "VALIDATE_PRESSURE_DIR=" + pressureDir,
		// The gate reads this host whichever Docker runs the pass; this Docker is the simpler double.
		"VALIDATE_SCREENS_DOCKER_ZONE="}
	run := runValidate(t, "infra/staging/validate.sh", []string{validatedSHA}, append(env, extraEnv...)...)
	return run, h
}

func screensRan(run validateRun) bool {
	return strings.Contains(readOrEmpty(filepath.Join(run.dir, "docker")), "ran")
}

func waits(run validateRun) int {
	return strings.Count(readOrEmpty(filepath.Join(run.dir, "sleeps")), "30\n")
}

// screensStatus is the last staging/screens state the run posted.
func screensStatus(run validateRun) string {
	last := ""
	for _, line := range strings.Split(readOrEmpty(filepath.Join(run.dir, "statuses")), "\n") {
		var status struct{ Context, State string }
		if json.Unmarshal([]byte(line), &status) == nil && status.Context == "staging/screens" {
			last = status.State
		}
	}
	return last
}

// 539c0e65b: load 14.5, but IO pressure 2.22% and memory 0.22%. The pass runs at once.
func TestTheStagingScreenPassRunsOnAHostWithRoomWhateverItsLoad(t *testing.T) {
	w := windowOf(t, "539c0e65b")
	run, _ := pressureGateRun(t, writePressure(t, w.io, w.memory, w.load))
	text := run.out + run.stagingLog
	if !screensRan(run) {
		t.Fatalf("the screen pass did not run on a host with room:\n%s", text)
	}
	if !strings.Contains(text, "memory pressure 0.22% and IO pressure 2.22% over five minutes") {
		t.Errorf("the log does not say what pressure the pass started at:\n%s", text)
	}
	if n := waits(run); n != 0 {
		t.Errorf("the pass waited %d times on a host with room", n)
	}
}

// 7d9f860ea, the least saturated of the refused windows: the pass checks eleven times with
// ten waits between, does not start, says why and reports staging/screens as failed.
func TestTheStagingScreenPassDoesNotRunOnASaturatedHost(t *testing.T) {
	w := windowOf(t, "7d9f860ea")
	dir := writePressure(t, w.io, w.memory, w.load)
	env, reads := pressureSequence(t, dir, ioPressure(w.io))
	run, _ := pressureGateRun(t, dir, env...)
	text := run.out + run.stagingLog
	if screensRan(run) {
		t.Fatalf("the screen pass ran on a saturated host:\n%s", text)
	}
	if !strings.Contains(text, "the host stayed under pressure and the screen pass did not run") {
		t.Errorf("the run does not say why the screen pass did not run:\n%s", text)
	}
	if n := waits(run); n != 10 {
		t.Errorf("the pass waited %d times 30 s, want 10", n)
	}
	if n := reads(); n != 11 {
		t.Errorf("the gate checked the pressure %d times, want 11", n)
	}
	if got := screensStatus(run); got != "failure" {
		t.Errorf("staging/screens is %q, want failure; posted:\n%s\nlog:\n%s", got, readOrEmpty(filepath.Join(run.dir, "statuses")), run.out+run.stagingLog)
	}
}

// The check that admits the host starts the pass. A second read right after it refused the
// host with no wait when IO crossed the maximum between the two (review of #1288).
func TestTheStagingScreenPassStartsOnTheCheckThatAdmitsIt(t *testing.T) {
	dir := writePressure(t, 0, 0.22, 14.5)
	env, reads := pressureSequence(t, dir, ioPressure(4.99, 5.12))
	run, _ := pressureGateRun(t, dir, env...)
	if !screensRan(run) {
		t.Fatalf("the pass did not run after a check admitted the host:\n%s", run.out+run.stagingLog)
	}
	if n := reads(); n != 1 {
		t.Errorf("the gate read the pressure %d times after admitting the host, want 1", n)
	}
	if n := waits(run); n != 0 {
		t.Errorf("the pass waited %d times", n)
	}
}

// Pressure that drops during the wait lets the pass start at the next check.
func TestTheStagingScreenPassStartsWhenThePressureDropsDuringTheWait(t *testing.T) {
	dir := writePressure(t, 0, 0.22, 14.5)
	env, _ := pressureSequence(t, dir, ioPressure(9, 9, 9, 1))
	run, _ := pressureGateRun(t, dir, env...)
	if !screensRan(run) {
		t.Fatalf("the pass did not run once the pressure dropped:\n%s", run.out+run.stagingLog)
	}
	if n := waits(run); n != 3 {
		t.Errorf("the pass waited %d times, want 3", n)
	}
}

// A pressure that stops being readable at the last check is reported as that, not as a host
// that stayed under pressure.
func TestTheStagingScreenPassSaysWhenThePressureCannotBeRead(t *testing.T) {
	dir := writePressure(t, 0, 0.22, 14.5)
	contents := ioPressure(9, 9, 9, 9, 9, 9, 9, 9, 9, 9)
	contents = append(contents, "some nothing\n")
	env, reads := pressureSequence(t, dir, contents)
	run, _ := pressureGateRun(t, dir, env...)
	text := run.out + run.stagingLog
	if screensRan(run) {
		t.Fatalf("the pass ran without a readable pressure:\n%s", text)
	}
	if !strings.Contains(text, "the host's pressure could not be checked; the screen pass did not run") || strings.Contains(text, "stayed under pressure") {
		t.Errorf("the run does not say the pressure could not be read:\n%s", text)
	}
	if n, r := waits(run), reads(); n != 10 || r != 11 {
		t.Errorf("the gate waited %d times and read %d times, want 10 and 11: it gave up before the last check", n, r)
	}
	if got := screensStatus(run); got != "failure" {
		t.Errorf("staging/screens is %q, want failure", got)
	}
}

func windowOf(t *testing.T, commit string) measuredWindow {
	t.Helper()
	for _, w := range measuredWindows {
		if w.commit == commit {
			return w
		}
	}
	t.Fatalf("no measured window for %s", commit)
	return measuredWindow{}
}

// A read that prints a value and then fails is not taken for that value.
func TestTheScreenPassGateDoesNotTrustAFailedRead(t *testing.T) {
	stub := t.TempDir()
	dir := writePressure(t, 0.10, 0.10, 1)
	body := `if [[ "${!#}" == "` + filepath.Join(dir, "io") + `" ]]; then echo 0.10; exit 1; fi
exec ` + lookPath(t, "awk") + ` "$@"`
	if err := os.WriteFile(filepath.Join(stub, "awk"), []byte("#!/usr/bin/env bash\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", filepath.Join(repoRoot(), "infra/validate/host-pressure.sh"), dir, "2", "5")
	cmd.Env = append(os.Environ(), "PATH="+stub+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Errorf("a failed read of the io file: %v, want exit 2\n%s", err, out)
	}
}
