// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Hermetic tests of what the CLI journey is built from. The journey itself
// (journey_cli_live_test.go) runs against staging only.

func TestPublishedCLIVersionIsAnExactVersion(t *testing.T) {
	// A range or a dist-tag would let npm pick a version nobody chose.
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(PublishedCLIVersion) {
		t.Fatalf("PublishedCLIVersion = %q, want an exact version such as 0.4.0", PublishedCLIVersion)
	}
}

func TestDockerArgsPassTheTokenByNameOnly(t *testing.T) {
	const token = "eyJ-secret-token-value"
	runner := CLIRunner{Dir: "/tmp/cli", Image: CLINodeImage, APIURL: "https://cloud.example/engine", CloudURL: "https://cloud.example", Token: token}

	args := runner.DockerArgs("loopscale-cli-test", true, CLIBinary(), "whoami", "--json")

	joined := strings.Join(args, " ")
	if strings.Contains(joined, token) {
		t.Fatalf("the token is on the docker command line: %s", joined)
	}
	if !containsPair(args, "-e", "LOOPSCALE_TOKEN") {
		t.Fatalf("docker does not receive LOOPSCALE_TOKEN from its environment: %v", args)
	}
	for _, want := range [][2]string{
		{"-v", "/tmp/cli:/work"},
		{"-w", "/work/project"},
		{"--network", "host"},
		{"-e", "LOOPSCALE_URL=https://cloud.example/engine"},
		{"-e", "LOOPSCALE_CLOUD_URL=https://cloud.example"},
		{"--name", "loopscale-cli-test"},
	} {
		if !containsPair(args, want[0], want[1]) {
			t.Errorf("missing %s %s in %v", want[0], want[1], args)
		}
	}
	tail := args[len(args)-4:]
	if strings.Join(tail, " ") != CLINodeImage+" /work/node_modules/.bin/loopscale whoami --json" {
		t.Errorf("the command after the image is %v", tail)
	}
	if !containsPair(runner.DockerArgs("loopscale-cli-test", false, "npm", "install"), "-w", "/work") {
		t.Errorf("a command outside the project does not run from /work")
	}
}

func containsPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestWriteCLIProjectWritesTheAppAndItsDescriptor(t *testing.T) {
	dir := t.TempDir()
	if err := WriteCLIProject(dir, "cli-validate", ""); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "project")
	server, err := os.ReadFile(filepath.Join(project, "server.js"))
	if err != nil || !strings.Contains(string(server), "env-probe") {
		t.Fatalf("server.js of the probe app not written: %v", err)
	}
	descriptor, err := os.ReadFile(filepath.Join(project, "loopscale.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"project: cli-validate\n", "  app:\n", "    runtime: node\n", "    start: node server.js\n", "    port: 3000\n"} {
		if !strings.Contains(string(descriptor), want) {
			t.Errorf("loopscale.yaml lacks %q:\n%s", want, descriptor)
		}
	}
	if _, err := os.Stat(filepath.Join(project, ".loopzero")); !os.IsNotExist(err) {
		t.Errorf("the project carries a LoopZero manifest; the CLI must build its own from loopscale.yaml")
	}
	if _, err := os.Stat(filepath.Join(project, "REVISION")); !os.IsNotExist(err) {
		t.Errorf("an empty revision wrote a REVISION file")
	}
}

func TestJWTEmailReadsTheEmailClaim(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"email":"someone@example.com","sub":"u1"}`))
	email, err := JWTEmail("eyJhbGciOiJSUzI1NiJ9." + payload + ".c2ln")
	if err != nil || email != "someone@example.com" {
		t.Fatalf("email %q, %v", email, err)
	}
	if _, err := JWTEmail("opaque-token"); err == nil {
		t.Error("a token that is not a JWT gave no error")
	}
	noEmail := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"u1"}`))
	if _, err := JWTEmail("h." + noEmail + ".s"); err == nil {
		t.Error("a JWT without an email claim gave no error")
	}
}

func TestWriteCLIProjectRevisionChangesTheSourceAndCanBeRemoved(t *testing.T) {
	dir := t.TempDir()
	if err := WriteCLIProject(dir, "cli-validate", "second"); err != nil {
		t.Fatal(err)
	}
	revision, err := os.ReadFile(filepath.Join(dir, "project", "REVISION"))
	if err != nil || string(revision) != "second\n" {
		t.Fatalf("REVISION = %q, %v", revision, err)
	}
	if err := WriteCLIProject(dir, "cli-validate", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "project", "REVISION")); !os.IsNotExist(err) {
		t.Errorf("REVISION is still there after a write without a revision")
	}
}

func TestDecodeLastJSONLineReadsTheResultLine(t *testing.T) {
	var out struct {
		Status string `json:"status"`
	}
	if err := DecodeLastJSONLine("Building...\n{\"status\":\"success\"}\n\n", &out); err != nil || out.Status != "success" {
		t.Fatalf("status %q, %v", out.Status, err)
	}
	if err := DecodeLastJSONLine("", &out); err == nil {
		t.Error("empty output decoded without error")
	}
	if err := DecodeLastJSONLine("not json", &out); err == nil {
		t.Error("a line that is not JSON decoded without error")
	}
}

// A deploy that exited 0 with no status failed step 7 of the staging journey on
// 2026-12-21, and the failure showed nothing the CLI had printed. The report a
// failed assertion carries holds the exit code and the end of both streams.
func TestCLIResultReportShowsTheExitCodeAndBothStreams(t *testing.T) {
	result := CLIResult{
		Stdout:   strings.Repeat("x", 5000) + "\n{\"code\":\"STREAM_CLOSED\",\"exit_code\":3}",
		Stderr:   "Deploy stream closed before completion",
		ExitCode: 0,
	}
	report := result.Report()
	for _, want := range []string{"exit code 0", `"code":"STREAM_CLOSED"`, "Deploy stream closed before completion"} {
		if !strings.Contains(report, want) {
			t.Errorf("report %q does not contain %q", report, want)
		}
	}
	if len(report) > 3000 {
		t.Errorf("report is %d bytes, want the streams cut to their ends", len(report))
	}
}

func TestCLIResultReportNamesAnEmptyStream(t *testing.T) {
	report := CLIResult{ExitCode: 3}.Report()
	if !strings.Contains(report, "stdout: (empty)") || !strings.Contains(report, "stderr: (empty)") {
		t.Errorf("report %q does not say both streams were empty", report)
	}
}

// fakeDocker writes a docker that logs every call to calls and, for "run",
// sleeps until it is killed. rm prints rmMessage and exits with rmExit.
func fakeDocker(t *testing.T, rmExit int, rmMessage string) (bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	bin = filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\n" +
		"case \"$1\" in\n" +
		"run) exec sleep 30 ;;\n" +
		"rm) echo '" + rmMessage + "' >&2; exit " + strconv.Itoa(rmExit) + " ;;\n" +
		"esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func runUntilTimeout(t *testing.T, bin string) error {
	t.Helper()
	runner := CLIRunner{Dir: t.TempDir(), Image: CLINodeImage, Docker: bin}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := runner.Run(ctx, false, "npm", "install")
	return err
}

// A killed docker client leaves its container running (a timed out step
// kept deploying on staging), so Run removes the container it named.
func TestRunRemovesItsContainerWhenTheContextEnds(t *testing.T) {
	bin, calls := fakeDocker(t, 0, "")

	if err := runUntilTimeout(t, bin); err == nil {
		t.Fatal("Run returned no error for a command the context stopped")
	}

	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("docker calls = %q, want a run and then a rm", lines)
	}
	run := strings.Fields(lines[0])
	name := ""
	for i := 0; i+1 < len(run); i++ {
		if run[i] == "--name" {
			name = run[i+1]
		}
	}
	if !strings.HasPrefix(name, "loopscale-cli-") {
		t.Fatalf("docker run names no container of its own: %q", lines[0])
	}
	if !strings.Contains(lines[0], "--rm") {
		t.Errorf("docker run does not remove the container when it exits: %q", lines[0])
	}
	if lines[1] != "rm -f "+name {
		t.Errorf("second docker call = %q, want rm -f %s", lines[1], name)
	}
}

func TestRunFailsWhenItCannotRemoveItsContainer(t *testing.T) {
	bin, _ := fakeDocker(t, 1, "Error response from daemon: cannot remove")

	err := runUntilTimeout(t, bin)
	if err == nil || !strings.Contains(err.Error(), "remove the container") || !strings.Contains(err.Error(), "cannot remove") {
		t.Fatalf("Run error = %v, want one that says the container was not removed and why", err)
	}
}

// --rm removes a container whose command ended on its own between the
// timeout and the removal; that is not a failure to clean up.
func TestRunAcceptsAContainerThatIsAlreadyGone(t *testing.T) {
	bin, _ := fakeDocker(t, 1, "Error response from daemon: No such container: loopscale-cli-x")

	err := runUntilTimeout(t, bin)
	if err == nil || strings.Contains(err.Error(), "remove the container") {
		t.Fatalf("Run error = %v, want the stopped command and no removal failure", err)
	}
}

func TestEachRunNamesADifferentContainer(t *testing.T) {
	if a, b := cliContainerName(), cliContainerName(); a == b {
		t.Fatalf("two runs share the container name %q", a)
	}
}
