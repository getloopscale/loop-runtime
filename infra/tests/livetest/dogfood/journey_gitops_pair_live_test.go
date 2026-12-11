// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// The GitOps pair journey: two projects of one team deploy at the same time,
// and both releases become the active one.
//
// Every project of a team deploys through the team's one GitOps repository,
// and every Argo CD Application of the team syncs it at main. A release used
// to be activated only when the synced revision was its own commit, so the
// push of the other project held it back until the sync timed out (#447).
//
//	step 1  both projects are deployed, side by side, from a source upload
//	step 2  both are deployed again at the same moment; the image is reused, so
//	        the two GitOps pushes land seconds apart, and both releases become
//	        the active one
//	step 3  both projects are deleted
//
// The app is fixtures/env-probe, as in the app lifecycle journey. A failed run
// leaves its projects for the next one to reuse.

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// gitopsPairProjects are the two projects of the journey, of one team.
var gitopsPairProjects = []string{"gitops-pair-a", "gitops-pair-b"}

const gitopsPairBudget = 25 * time.Minute

var _ = Describe("GitOps pair", Ordered, Label("live", "dogfood", "gitops-pair"), func() {
	var (
		ctx     context.Context
		cancel  context.CancelFunc
		engine  *Engine
		sources = map[string]string{}
	)

	// deployPair submits one build per project at the same moment and waits
	// until each project's active release is its own build. It returns the
	// first failure, naming the project.
	deployPair := func(step string) error {
		GinkgoHelper()
		errs := make([]error, len(gitopsPairProjects))
		var wg sync.WaitGroup
		for i, project := range gitopsPairProjects {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				errs[i] = deployOne(ctx, engine, step, project, sources[project])
			}()
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
		return nil
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), gitopsPairBudget)
		DeferCleanup(func() { cancel() })
		env := DefaultEnv()
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred(), "the identity's token")
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health before the journey")
		engine = NewEngine(env, jwt)
	})

	It("step 1: deploys two projects of one team side by side", func() {
		var team string
		for _, project := range gitopsPairProjects {
			target, err := engine.EnsureProject(ctx, project)
			Expect(err).ToNot(HaveOccurred(), "step 1: create the project "+project)
			Expect(target.Reused).To(BeFalse(), "step 1: the plan must allow both projects")
			if team == "" {
				team = target.TenantID
			}
			Expect(target.TenantID).To(Equal(team), "step 1: both projects belong to one team")

			manifest, err := ProbeAppManifest(project)
			Expect(err).ToNot(HaveOccurred(), "step 1: read the manifest of "+project)
			bundle, err := ProbeAppBundle(project)
			Expect(err).ToNot(HaveOccurred(), "step 1: bundle "+project)
			sourceID, err := engine.UploadSource(ctx, manifest, bundle)
			Expect(err).ToNot(HaveOccurred(), "step 1: upload the source of "+project)
			sources[project] = sourceID
		}
		Expect(deployPair("step 1")).To(Succeed())
	})

	It("step 2: activates both releases when the two deploys push at the same moment", func() {
		Expect(sources).To(HaveLen(len(gitopsPairProjects)), "step 2 needs the sources of step 1")
		Expect(deployPair("step 2")).To(Succeed())
	})

	It("step 3: deletes both projects", func() {
		for _, project := range gitopsPairProjects {
			err := engine.json(ctx, http.MethodDelete, "/api/v1/projects/"+url.PathEscape(project), idempotencyKey(), nil, nil)
			Expect(err).ToNot(HaveOccurred(), "step 3: delete "+project)
		}
	})
})

// deployOne submits a build of source to project's production environment and
// waits until its release is the active one.
func deployOne(ctx context.Context, engine *Engine, step, project, source string) error {
	id, err := engine.SubmitBuild(ctx, map[string]any{
		"project_id":  project,
		"environment": ProbeEnvironment,
		"commit_sha":  source,
		"apps": []map[string]any{{
			"name": ProbeApp, "type": "server", "runtime": "node",
			"port": ProbePort, "start": "node server.js",
		}},
	})
	if err != nil {
		return fmt.Errorf("%s: submit the build of %s: %w", step, project, err)
	}
	By(fmt.Sprintf("%s: build %s of %s submitted", step, id, project))

	var failed error
	err = WaitFor(ctx, step+": build "+id+" of "+project+" succeeds", buildTimeout, pollInterval, func(ctx context.Context) (bool, string) {
		build, err := engine.GetBuild(ctx, id)
		if err != nil {
			return false, err.Error()
		}
		switch BuildOutcome(build.Status) {
		case "succeeded":
			return true, ""
		case "failed":
			failed = fmt.Errorf("%s: build %s of %s ended %s: %s", step, id, project, build.Status, build.Error)
			return true, ""
		}
		return false, "build status " + build.Status
	})
	if err != nil {
		return err
	}
	if failed != nil {
		return failed
	}

	return WaitFor(ctx, step+": the release of build "+id+" of "+project+" becomes the active one", releaseTimeout, pollInterval, func(ctx context.Context) (bool, string) {
		status, err := engine.Status(ctx, project, ProbeEnvironment)
		if err != nil {
			return false, err.Error()
		}
		if status.ActiveRelease == nil {
			return false, "no active release, sync " + status.SyncStatus
		}
		if status.ActiveRelease.BuildID != id {
			return false, "the active release is of build " + status.ActiveRelease.BuildID
		}
		By(fmt.Sprintf("%s: release %s of %s is active", step, status.ActiveRelease.ID, project))
		return true, ""
	})
}
