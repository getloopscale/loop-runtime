// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The building blocks of the CLI journey (journey_cli_live_test.go): the
// published `loopscale` package, installed from npm into an empty directory
// and run the way a user runs it. Nothing here is tied to Ginkgo, so
// cli_journey_test.go covers it without staging.

const (
	// PublishedCLIVersion is the version of the `loopscale` npm package the
	// journey installs. It names a version already on npm, and it moves only
	// when someone bumps it here, after the release it names is published.
	PublishedCLIVersion = "0.8.0"

	// CLINodeImage runs npm and the CLI. The staging host has Docker and no
	// node, so the CLI runs in a container on the host's network, which
	// resolves the staging names the way the host does. The CLI needs
	// Node 22.15 or later from 0.5.0 on.
	CLINodeImage = "node:24-slim"

	// CLIProject is the project the journey creates through the CLI. Nothing
	// else uses the name.
	CLIProject = "cli-validate"

	cliWorkMount = "/work"
	cliHomeDir   = "home"
	cliCacheDir  = "npm-cache"
	cliProjectIn = "project"
)

// CLIRunner runs npm and the `loopscale` CLI in a container. Dir is a
// directory of the host mounted at /work: npm installs there, HOME and the
// npm cache live there, and the project the CLI deploys is in its project/.
type CLIRunner struct {
	Dir   string
	Image string
	// APIURL is LOOPSCALE_URL: the engine API as the CLI reaches it.
	APIURL string
	// CloudURL is LOOPSCALE_CLOUD_URL: where the CLI checks a token.
	CloudURL string
	// Token goes to the CLI as LOOPSCALE_TOKEN, the login the CLI documents
	// for CI. It is passed through the environment of docker, never on a
	// command line.
	Token string
	// Docker is the docker binary; empty means docker on PATH.
	Docker string
}

// CLIResult is what one command printed and how it ended.
type CLIResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// cliReportTail is how much of the end of each stream a report keeps: the
// result and the error a command prints come last.
const cliReportTail = 1200

// Report is what a failed step shows of the command: its exit code and the end
// of what it printed on stdout and stderr.
func (r CLIResult) Report() string {
	tail := func(s string) string {
		s = strings.TrimSpace(s)
		if s == "" {
			return "(empty)"
		}
		if len(s) > cliReportTail {
			s = "..." + s[len(s)-cliReportTail:]
		}
		return s
	}
	return fmt.Sprintf("exit code %d\nstdout: %s\nstderr: %s", r.ExitCode, tail(r.Stdout), tail(r.Stderr))
}

// DockerArgs are the arguments of `docker` that run command in the container
// called name, from the project directory when inProject is set.
func (r CLIRunner) DockerArgs(name string, inProject bool, command ...string) []string {
	workdir := cliWorkMount
	if inProject {
		workdir = cliWorkMount + "/" + cliProjectIn
	}
	args := []string{
		"run", "--rm", "--name", name, "--network", "host",
		"--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
		"-v", r.Dir + ":" + cliWorkMount,
		"-w", workdir,
		"-e", "HOME=" + cliWorkMount + "/" + cliHomeDir,
		"-e", "npm_config_cache=" + cliWorkMount + "/" + cliCacheDir,
		"-e", "npm_config_update_notifier=false",
		"-e", "CI=1",
		"-e", "NO_COLOR=1",
		"-e", "LOOPSCALE_URL=" + r.APIURL,
		"-e", "LOOPSCALE_CLOUD_URL=" + r.CloudURL,
		// The name alone: docker copies the value from its own environment.
		"-e", "LOOPSCALE_TOKEN",
		r.Image,
	}
	return append(args, command...)
}

// cliContainerName is a name no other run uses, so Run can remove the
// container it started when its context ends.
func cliContainerName() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("read random bytes for a container name: %v", err))
	}
	return "loopscale-cli-" + hex.EncodeToString(b)
}

// cliRemoveTimeout bounds the docker rm that follows a stopped command.
const cliRemoveTimeout = time.Minute

// removeContainer removes the container a stopped command left. Killing the
// docker client does not stop its container: on staging a timed out step left
// one that kept deploying. A container already gone, which --rm does when the
// command ends on its own, is not an error.
func (r CLIRunner) removeContainer(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cliRemoveTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, r.docker(), "rm", "-f", name).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "No such container") {
		return fmt.Errorf("remove the container %s: %w (%s)", name, err, truncate(strings.TrimSpace(string(out)), 400))
	}
	return nil
}

func (r CLIRunner) docker() string {
	if r.Docker != "" {
		return r.Docker
	}
	return "docker"
}

// CLIBinary is the path of the installed CLI inside the container.
func CLIBinary() string {
	return cliWorkMount + "/node_modules/.bin/loopscale"
}

// Run runs command in the container and returns what it printed. A command
// that ran and exited non-zero is not an error: the result carries the code.
func (r CLIRunner) Run(ctx context.Context, inProject bool, command ...string) (CLIResult, error) {
	name := cliContainerName()
	cmd := exec.CommandContext(ctx, r.docker(), r.DockerArgs(name, inProject, command...)...)
	cmd.Env = append(os.Environ(), "LOOPSCALE_TOKEN="+r.Token)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	result := CLIResult{Stdout: stdout.String(), Stderr: stderr.String()}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return result, nil
	case errors.As(err, &exit) && ctx.Err() == nil:
		result.ExitCode = exit.ExitCode()
		return result, nil
	default:
		runErr := fmt.Errorf("docker run %s: %w (stderr: %s)", strings.Join(command, " "), err, truncate(strings.TrimSpace(stderr.String()), 400))
		if ctx.Err() != nil {
			return result, errors.Join(runErr, r.removeContainer(name))
		}
		return result, runErr
	}
}

// Loopscale runs the installed CLI with args from the project directory.
func (r CLIRunner) Loopscale(ctx context.Context, args ...string) (CLIResult, error) {
	return r.Run(ctx, true, append([]string{CLIBinary()}, args...)...)
}

// LoopscaleJSON runs the CLI with args and decodes the last line it printed
// on stdout into out. It fails on a non-zero exit, naming the command and
// what it printed.
func (r CLIRunner) LoopscaleJSON(ctx context.Context, out any, args ...string) (CLIResult, error) {
	result, err := r.Loopscale(ctx, args...)
	if err != nil {
		return result, err
	}
	if result.ExitCode != 0 {
		return result, fmt.Errorf("loopscale %s failed: %s", strings.Join(args, " "), result.Report())
	}
	if err := DecodeLastJSONLine(result.Stdout, out); err != nil {
		return result, fmt.Errorf("loopscale %s: %w\n%s", strings.Join(args, " "), err, result.Report())
	}
	return result, nil
}

// DecodeLastJSONLine decodes the last non-empty line of output into out: a
// `--json` command prints its result there.
func DecodeLastJSONLine(output string, out any) error {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if last == "" {
		return errors.New("the command printed nothing on stdout")
	}
	if err := json.Unmarshal([]byte(last), out); err != nil {
		return fmt.Errorf("the last line is not JSON (%w): %s", err, truncate(last, 400))
	}
	return nil
}

// CLIProjectDescriptor is the loopscale.yaml of the probe app as a user
// writes it: one node server, no services.json, so the CLI builds the
// manifest from the descriptor.
func CLIProjectDescriptor(project string) string {
	return fmt.Sprintf(`project: %s
apps:
  %s:
    path: .
    type: server
    runtime: node
    start: node server.js
    port: %d
`, project, ProbeApp, ProbePort)
}

// WriteCLIProject writes the probe app (fixtures/env-probe, without its
// LoopZero manifest) and its loopscale.yaml under dir/project. A non-empty
// revision goes into a REVISION file: it changes the source the CLI uploads,
// so the API builds a new release, and the same revision gives the same
// source on every run, so the API can reuse its image.
func WriteCLIProject(dir, project, revision string) error {
	target := filepath.Join(dir, cliProjectIn)
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"package.json", "package-lock.json", "server.js"} {
		data, err := probeFixture.ReadFile(probeFixtureRoot + "/" + name)
		if err != nil {
			return fmt.Errorf("read the probe app's %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(target, name), data, 0o644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(target, "loopscale.yaml"), []byte(CLIProjectDescriptor(project)), 0o644); err != nil {
		return err
	}
	revisionFile := filepath.Join(target, "REVISION")
	if revision == "" {
		if err := os.Remove(revisionFile); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return os.WriteFile(revisionFile, []byte(revision+"\n"), 0o644)
}

// JWTEmail is the email claim of a JWT, read without checking the signature:
// the journey compares it with the account the CLI reports.
func JWTEmail(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("the token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", fmt.Errorf("decode the JWT payload: %w", err)
	}
	var claims struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("read the JWT claims: %w", err)
	}
	if claims.Email == "" {
		return "", errors.New("the JWT has no email claim")
	}
	return claims.Email, nil
}

// PrepareCLIDir creates the directories the container writes to. They are
// made here, as the user that runs docker, so nothing in Dir belongs to root
// when the journey removes it.
func PrepareCLIDir(dir string) error {
	for _, sub := range []string{cliHomeDir, cliCacheDir, cliProjectIn} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"cli-journey","private":true}`+"\n"), 0o644)
}
