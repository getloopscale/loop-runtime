// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// The CLI journey: the `loopscale` package as published on npm, installed
// into an empty directory and driven the way a user drives it, against the
// environment the suite is pointed at (staging, from infra/validate/validate.sh).
//
// It fails when any of these stops working:
//
//	step 1  npm installs the pinned version (PublishedCLIVersion) and it
//	        reports that version
//	step 2  the CLI signs in without a browser, with LOOPSCALE_TOKEN, as the
//	        validation identity
//	step 3  `project create` makes the journey's project
//	step 4  `deploy` builds the probe app from loopscale.yaml and serves it on
//	        the URL it prints
//	step 5  `logs --build` returns the build's log
//	step 6  `logs --runtime` shows a line the running app logged
//	step 7  a second `deploy` of a changed source makes a new release active
//	step 8  `rollback` brings the first release back
//	step 9  `project delete` removes the project and takes its URL down
//
// The CLI runs in a node container (CLINodeImage) on the host's network: the
// staging host has Docker and no node. The token goes to docker through its
// environment and is never on a command line nor printed. The journey makes
// its own project (CLIProject), removes one an earlier run left, and deletes
// it at the end, from the API if a step failed before step 9.

package dogfood

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// cliJourneyBudget bounds the whole journey: up to two builds of the probe app
	// and the waits around them.
	cliJourneyBudget = 25 * time.Minute

	cliInstallTimeout   = 5 * time.Minute
	cliCommandTimeout   = 2 * time.Minute
	cliDeployTimeout    = 15 * time.Minute // a first build pulls the base image and pushes the app's
	cliRollbackTimeout  = 6 * time.Minute
	cliServeTimeout     = 3 * time.Minute // the route of a new release answers 404 for a few seconds
	cliRuntimeLogWindow = 25              // seconds one `logs --runtime` is left to stream
	cliRuntimeLogWait   = 2 * time.Minute
	cliProjectGone      = 5 * time.Minute
	// cliDeleteTimeout covers `project delete`, which since loopscale 0.7.0 waits
	// up to 10 minutes for a deletion the API runs in the background.
	cliDeleteTimeout = 11 * time.Minute
)

// cliProjectList is what `project list --json` answers.
type cliProjectList struct {
	Projects []struct {
		Name string `json:"name"`
	} `json:"projects"`
}

// cliStatus is what `status --json` answers.
type cliStatus struct {
	LastBuild *struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"last_build"`
	ActiveRelease *struct {
		ID      string `json:"id"`
		BuildID string `json:"build_id"`
		Status  string `json:"status"`
	} `json:"active_release"`
	URL string `json:"url"`
}

var _ = Describe("CLI", Ordered, Label("live", "dogfood", "cli"), func() {
	var (
		ctx      context.Context
		cancel   context.CancelFunc
		env      Env
		engine   *Engine
		cli      CLIRunner
		email    string
		appURL   string
		release1 string
		build1   string
		release2 string
		deleted  bool
	)

	must := func(step string, err error) {
		GinkgoHelper()
		if err == nil {
			return
		}
		if step == "" { // a wait already names its step
			Fail(err.Error())
		}
		Fail(fmt.Sprintf("%s: %v", step, err))
	}

	// run runs the CLI with its own deadline and decodes its JSON answer. The
	// result's Report goes in the message of any assertion on that answer, so a
	// failed step shows what the CLI printed.
	run := func(step string, timeout time.Duration, out any, args ...string) CLIResult {
		GinkgoHelper()
		runCtx, cancelRun := context.WithTimeout(ctx, timeout)
		defer cancelRun()
		result, err := cli.LoopscaleJSON(runCtx, out, args...)
		must(step, err)
		return result
	}

	status := func(step string) cliStatus {
		GinkgoHelper()
		var read cliStatus
		run(step+": loopscale status --json", cliCommandTimeout, &read, "status", "--json")
		return read
	}

	projectListed := func(step string) bool {
		GinkgoHelper()
		var list cliProjectList
		run(step+": loopscale project list --json", cliCommandTimeout, &list, "project", "list", "--json")
		for _, project := range list.Projects {
			if project.Name == CLIProject {
				return true
			}
		}
		return false
	}

	deleteProject := func(step string) {
		GinkgoHelper()
		var answer struct {
			Project string `json:"project"`
			Status  string `json:"status"`
		}
		result := run(step+": loopscale project delete "+CLIProject+" --yes --json", cliDeleteTimeout, &answer,
			"project", "delete", CLIProject, "--yes", "--json")
		Expect(answer.Status).To(Equal("deleted"), step+": the CLI reports the project deleted\n%s", result.Report())
		must("", WaitFor(ctx, step+": `project list` no longer has "+CLIProject, cliProjectGone, pollInterval, func(context.Context) (bool, string) {
			return !projectListed(step), "still listed"
		}))
	}

	serves := func(step string) {
		GinkgoHelper()
		must("", WaitFor(ctx, step+": GET "+appURL+"/health answers 200", cliServeTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			code, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return false, err.Error()
			}
			return code == http.StatusOK, fmt.Sprintf("HTTP %d", code)
		}))
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), cliJourneyBudget)
		DeferCleanup(func() { cancel() })
		env = DefaultEnv()
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred(), "the validation identity's token")
		email, err = JWTEmail(jwt)
		Expect(err).ToNot(HaveOccurred(), "the email of the validation identity")
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health before the journey")
		engine = NewEngine(env, jwt)

		dir, err := os.MkdirTemp("", "cli-journey-")
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(dir) })
		Expect(PrepareCLIDir(dir)).To(Succeed())
		Expect(WriteCLIProject(dir, CLIProject, "")).To(Succeed())
		cloud := strings.TrimRight(env.CloudBaseURL, "/")
		cli = CLIRunner{Dir: dir, Image: CLINodeImage, APIURL: cloud + "/engine", CloudURL: cloud, Token: jwt}

		// A step that failed before step 9 leaves the project; the API takes it down
		// so the next run and the plan's project count start clean.
		DeferCleanup(func() {
			if deleted {
				return
			}
			cleanup, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancelCleanup()
			err := engine.DeleteProject(cleanup, CLIProject)
			if err != nil && !IsNotFound(err) {
				GinkgoWriter.Printf("cleanup: could not delete %s: %v\n", CLIProject, err)
			}
		})
	})

	It("step 1: installs the pinned loopscale package from npm into an empty directory", func() {
		installCtx, cancelInstall := context.WithTimeout(ctx, cliInstallTimeout)
		defer cancelInstall()
		installed, err := cli.Run(installCtx, false, "npm", "install", "--no-audit", "--no-fund", "--loglevel=error", "loopscale@"+PublishedCLIVersion)
		must("step 1: npm install loopscale@"+PublishedCLIVersion, err)
		Expect(installed.ExitCode).To(Equal(0), "step 1: npm install loopscale@%s: %s", PublishedCLIVersion, truncate(installed.Stderr, 600))

		version, err := cli.Loopscale(installCtx, "--version")
		must("step 1: loopscale --version", err)
		Expect(version.ExitCode).To(Equal(0), "step 1: loopscale --version: %s", version.Stderr)
		Expect(strings.TrimSpace(version.Stdout)).To(Equal(PublishedCLIVersion), "step 1: the installed CLI reports the pinned version")
	})

	It("step 2: signs in without a browser as the validation identity", func() {
		var whoami struct {
			Authenticated bool   `json:"authenticated"`
			Email         string `json:"email"`
			Team          string `json:"team"`
		}
		run("step 2: loopscale whoami --json", cliCommandTimeout, &whoami, "whoami", "--json")
		Expect(whoami.Authenticated).To(BeTrue(), "step 2: the API accepts LOOPSCALE_TOKEN")
		Expect(whoami.Email).To(Equal(email), "step 2: the CLI acts as the validation identity")
		Expect(whoami.Team).ToNot(BeEmpty(), "step 2: the CLI names the team it acts in")
	})

	It("step 3: creates the journey's project", func() {
		if projectListed("step 3") {
			By("step 3: an earlier run left " + CLIProject + "; deleting it first")
			deleteProject("step 3")
		}
		var created struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		run("step 3: loopscale project create "+CLIProject+" --json", cliCommandTimeout, &created, "project", "create", CLIProject, "--json")
		Expect(created.Name).To(Equal(CLIProject), "step 3: the CLI reports the project it created")
		Expect(projectListed("step 3")).To(BeTrue(), "step 3: `project list` has "+CLIProject)
	})

	It("step 4: deploys the app from loopscale.yaml and serves it on the URL it prints", func() {
		var deployed struct {
			Status string `json:"status"`
			Apps   []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
				URL    string `json:"url"`
			} `json:"apps"`
		}
		result := run("step 4: loopscale deploy --json", cliDeployTimeout, &deployed, "deploy", "--json")
		Expect(deployed.Status).To(Equal("success"), "step 4: the deploy succeeds\n%s", result.Report())
		Expect(deployed.Apps).To(HaveLen(1), "step 4: the deploy reports the one app\n%s", result.Report())
		Expect(deployed.Apps[0].Name).To(Equal(ProbeApp))
		Expect(deployed.Apps[0].Status).To(Equal("deployed"))
		appURL = deployed.Apps[0].URL
		Expect(appURL).To(HavePrefix("https://"), "step 4: the deploy prints the app's URL")

		read := status("step 4")
		Expect(read.ActiveRelease).ToNot(BeNil(), "step 4: `status` shows an active release")
		Expect(read.LastBuild).ToNot(BeNil(), "step 4: `status` shows the build")
		Expect(read.URL).To(Equal(appURL), "step 4: `status` shows the URL the deploy printed")
		release1, build1 = read.ActiveRelease.ID, read.LastBuild.ID
		By("step 4: release " + release1 + " of build " + build1 + " is active")
		serves("step 4")
	})

	It("step 5: returns the build's log", func() {
		Expect(build1).ToNot(BeEmpty(), "step 5 needs the build of step 4")
		var log struct {
			BuildID string `json:"build_id"`
			Status  string `json:"status"`
			Entries []struct {
				Content string `json:"content"`
			} `json:"entries"`
		}
		run("step 5: loopscale logs --build "+build1+" --json", cliCommandTimeout, &log, "logs", "--build", build1, "--json")
		Expect(log.BuildID).To(Equal(build1))
		Expect(log.Status).To(Equal("SUCCEEDED"), "step 5: the log names the build's outcome")
		Expect(log.Entries).ToNot(BeEmpty(), "step 5: the build's log has lines")
	})

	It("step 6: shows a line the running app logged", func() {
		Expect(appURL).ToNot(BeEmpty(), "step 6 needs the app of step 4")
		raw := make([]byte, 12)
		_, err := rand.Read(raw)
		must("step 6: generate the marker", err)
		marker := "mk-cli-" + hex.EncodeToString(raw)
		code, err := CallApp(ctx, env.HTTPClient, appURL, "/health?marker="+marker)
		must("step 6: call the app with the marker", err)
		Expect(code).To(Equal(http.StatusOK), "step 6: the app answers the marked request")

		// `logs --runtime` follows the stream until it is stopped, so each try
		// runs under `timeout` in the container; exit 124 is that stop.
		must("", WaitFor(ctx, "step 6: `loopscale logs --runtime` prints the line with marker "+marker, cliRuntimeLogWait, 5*time.Second, func(ctx context.Context) (bool, string) {
			tryCtx, cancelTry := context.WithTimeout(ctx, time.Duration(cliRuntimeLogWindow+30)*time.Second)
			defer cancelTry()
			result, err := cli.Run(tryCtx, true, "timeout", fmt.Sprint(cliRuntimeLogWindow), CLIBinary(), "logs", "--runtime", "--since", "10m", "--json")
			if err != nil {
				return false, err.Error()
			}
			if strings.Contains(result.Stdout, marker) {
				return true, ""
			}
			lines := len(strings.Fields(strings.TrimSpace(result.Stdout)))
			return false, fmt.Sprintf("exit %d after printing %d lines without the marker, stderr %q (getloopscale/loop-cli#78: before 0.5.2 the stream was never opened)",
				result.ExitCode, lines, truncate(strings.TrimSpace(result.Stderr), 300))
		}))
	})

	It("step 7: a second deploy makes a new release active", func() {
		Expect(release1).ToNot(BeEmpty(), "step 7 needs the release of step 4")
		var deployed struct {
			Status string `json:"status"`
		}
		// A deploy of an unchanged source reuses the active release, so the second
		// deploy changes the source. The revision is fixed, so later runs reuse its image.
		must("step 7: change the source", WriteCLIProject(cli.Dir, CLIProject, "second release"))
		result := run("step 7: loopscale deploy --json", cliDeployTimeout, &deployed, "deploy", "--json")
		Expect(deployed.Status).To(Equal("success"), "step 7: the second deploy succeeds\n%s", result.Report())
		read := status("step 7")
		Expect(read.ActiveRelease).ToNot(BeNil(), "step 7: `status` shows an active release")
		release2 = read.ActiveRelease.ID
		Expect(release2).ToNot(Equal(release1), "step 7: the second deploy activates a new release")
		By("step 7: release " + release2 + " is active")
		serves("step 7")
	})

	It("step 8: rolls back to the first release", func() {
		Expect(release2).ToNot(BeEmpty(), "step 8 needs the release of step 7")
		var rolled struct {
			Status string `json:"status"`
		}
		run("step 8: loopscale rollback --yes --json", cliRollbackTimeout, &rolled, "rollback", "--yes", "--json")
		Expect(rolled.Status).To(Equal("completed"), "step 8: the CLI waits for the rollback to complete")
		read := status("step 8")
		Expect(read.ActiveRelease).ToNot(BeNil(), "step 8: `status` shows an active release")
		Expect(read.ActiveRelease.ID).To(Equal(release1), "step 8: the first release is active again")
		serves("step 8")
	})

	It("step 9: deletes the project and takes its URL down", func() {
		Expect(appURL).ToNot(BeEmpty(), "step 9 needs the app of step 4")
		deleteProject("step 9")
		deleted = true
		must("", WaitFor(ctx, "step 9: GET "+appURL+"/health no longer answers 200", cliProjectGone, pollInterval, func(ctx context.Context) (bool, string) {
			code, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return true, "" // nothing answers for the host any more
			}
			return code != http.StatusOK, "still HTTP 200"
		}))
	})
})
