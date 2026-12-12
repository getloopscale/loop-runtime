// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Probe failure: a user deploys a server whose declared healthcheck path answers 404. The
// release never becomes healthy and fails at the sync timeout, and the build says why: which
// probe failed, the path and port it requested and the status it got (#428). Before, the
// user saw only "Sync timeout: service did not become healthy within the time limit".
//
// The app is the probe app (fixtures/env-probe), which answers /health and 404 on any other
// path, deployed with "healthcheck": "/ready" to the journey's own project.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=probe-failure
package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// probeFailureProject is the journey's own project; it is deleted at the end.
	probeFailureProject = "probe-failure"
	// probeFailurePath is the healthcheck the deploy declares and the app does not serve.
	probeFailurePath = "/ready"
	// probeFailureTimeout covers the API's sync timeout (5 minutes from the release) and
	// the convergence loop's next pass.
	probeFailureTimeout = 8 * time.Minute
)

// buildDeploy is what GET /api/v1/builds/{id} says about a build's deploy.
type buildDeploy struct {
	Status       string `json:"status"`
	Error        string `json:"error"`
	DeployStatus string `json:"deploy_status"`
	DeployError  string `json:"deploy_error"`
}

var _ = Describe("Probe failure", Label("live", "dogfood", "probe-failure"), Ordered, func() {
	var (
		ctx     context.Context
		cancel  context.CancelFunc
		env     Env
		engine  *Engine
		target  ProbeTarget
		created bool
		buildID string
	)

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), 25*time.Minute)
		env = DefaultEnv()
		Expect(HealthcheckCloud(ctx, env)).To(Succeed())
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred())
		engine = NewEngine(env, jwt)
	})

	AfterAll(func() {
		// A context of its own: the journey's may be spent, and a failed run still removes
		// what it created.
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		if created {
			if err := engine.json(cleanup, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(target.Name), idempotencyKey(), nil, nil); err != nil {
				GinkgoWriter.Printf("cleanup: could not delete the project %s: %v\n", target.Name, err)
			}
		}
		cancel()
	})

	It("spec 1: a server whose healthcheck path answers 404 builds, and its deploy starts", func() {
		var err error
		target, err = engine.EnsureProject(ctx, probeFailureProject)
		Expect(err).ToNot(HaveOccurred(), "spec 1: create the project %s", probeFailureProject)
		Expect(target.Reused).To(BeFalse(), "spec 1: the plan refused the project %s; the journey deploys only to its own", probeFailureProject)
		created = true

		manifest, err := ProbeAppManifest(target.Name)
		Expect(err).ToNot(HaveOccurred())
		bundle, err := ProbeAppBundle(target.Name)
		Expect(err).ToNot(HaveOccurred())
		sourceID, err := engine.UploadSource(ctx, manifest, bundle)
		Expect(err).ToNot(HaveOccurred(), "spec 1: upload the source")
		buildID, err = engine.SubmitBuild(ctx, map[string]any{
			"project_id": target.Name, "environment": ProbeEnvironment, "commit_sha": sourceID,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort,
				"start": "node server.js", "healthcheck": probeFailurePath,
			}},
		})
		Expect(err).ToNot(HaveOccurred(), "spec 1: submit the build")

		Expect(WaitFor(ctx, "spec 1: build "+buildID+" succeeds", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			build, err := engine.GetBuild(ctx, buildID)
			if err != nil {
				return false, err.Error()
			}
			if BuildOutcome(build.Status) == "failed" {
				Fail(fmt.Sprintf("spec 1: build %s ended %s: %s", buildID, build.Status, build.Error))
			}
			return BuildOutcome(build.Status) == "succeeded", "build status " + build.Status
		})).To(Succeed())
	})

	It("spec 2: the deploy fails, and the build names the probe, its request and the 404 it got", func() {
		Expect(buildID).ToNot(BeEmpty(), "spec 2 needs the build of spec 1")
		var got buildDeploy
		Expect(WaitFor(ctx, "spec 2: the deploy of build "+buildID+" fails", probeFailureTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			got = buildDeploy{}
			if err := engine.json(ctx, http.MethodGet, "/api/v1/builds/"+url.PathEscape(buildID), nil, nil, &got); err != nil {
				return false, err.Error()
			}
			if got.DeployStatus == "succeeded" {
				Fail("spec 2: the deploy succeeded although the app answers 404 on " + probeFailurePath)
			}
			return got.DeployStatus == "failed", "deploy_status " + got.DeployStatus
		})).To(Succeed())

		Expect(got.DeployError).To(ContainSubstring("Sync timeout"), "deploy_error: %q", got.DeployError)
		Expect(got.DeployError).To(ContainSubstring(fmt.Sprintf("probe GET :%d%s answered 404", ProbePort, probeFailurePath)),
			"deploy_error does not name the probe and the status it got: %q", got.DeployError)
		Expect(got.DeployError).To(ContainSubstring("container "+ProbeApp), "deploy_error: %q", got.DeployError)
		for _, term := range []string{"ArgoCD", "argocd", "GitOps", "Gitea"} {
			Expect(strings.Contains(got.DeployError, term)).To(BeFalse(), "deploy_error names %s: %q", term, got.DeployError)
		}
	})
})
