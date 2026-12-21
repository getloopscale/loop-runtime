// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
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

	args := runner.DockerArgs(true, CLIBinary(), "whoami", "--json")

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
	} {
		if !containsPair(args, want[0], want[1]) {
			t.Errorf("missing %s %s in %v", want[0], want[1], args)
		}
	}
	tail := args[len(args)-4:]
	if strings.Join(tail, " ") != CLINodeImage+" /work/node_modules/.bin/loopscale whoami --json" {
		t.Errorf("the command after the image is %v", tail)
	}
	if !containsPair(runner.DockerArgs(false, "npm", "install"), "-w", "/work") {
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
