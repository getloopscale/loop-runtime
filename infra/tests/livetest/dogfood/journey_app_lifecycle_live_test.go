// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// The app lifecycle journey: a real app, deployed and operated through the
// public API the way a user does it, against the environment the suite is
// pointed at (staging, from infra/validate/validate.sh).
//
// It fails when any of these stops working:
//
//	step 1  a source upload builds, releases and serves on its public URL
//	step 1d a body over the edge's cap gets 413, one under it reaches the app,
//	        and a streamed response arrives as it is written (#678)
//	step 2  two secrets of one app both reach it after a redeploy of the
//	        same image
//	step 2a a second upload of the same source names the archive the first one
//	        stored, and its build downloads that same object
//	step 2b a promoted release reads the secrets of the environment it was
//	        promoted to, and none of the one it came from (#618)
//	step 2c an app reaches another environment's app through its public URL
//	        and not through its pods, Service address or Service name
//	step 3  a scale through the API changes the running Rollout
//	step 4  a line the app logs arrives on the runtime log stream
//	step 5  the metrics endpoint answers the app's ready replicas
//	step 7  a custom domain goes from added to serving the app over HTTPS, the
//	        loop-edge fleet serves it too, the API records its certificate, and a
//	        removed domain stops serving. In between, a promote to the environment
//	        that has the domain leaves the domain and the saved scale in place (#621), and so does a
//	        rollback to the release that ran before the domain (#625)
//	step 8  deleting the project stops its app in every cell and takes its
//	        public URL down (#254)
//
// The app is fixtures/env-probe, a node server with no dependency. The journey
// uses its own project (ProbeProject) and creates what it needs, so it runs on
// an empty tenant and on what an earlier run left behind. On a plan that
// allows one project it deploys to the project that holds the slot
// (Engine.EnsureProject). Only step 8 deletes, and the steps of an ordered
// journey stop at the first failure, so a failed run stays on the cluster to be
// looked at and the next run reuses the project. Every wait has a deadline and
// names its step when it passes.
//
// The values of the secrets are random, live in this process only and are
// never printed: the app answers the SHA-256 of a variable, and the journey
// compares digests.

package dogfood

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// journeyBudget bounds the whole journey. infra/validate/validate.sh gives
	// the suite a longer go test timeout, so a journey that runs out of time
	// fails here, naming its step.
	journeyBudget = 25 * time.Minute

	buildTimeout     = 12 * time.Minute // a first build pulls the base image and pushes the app's
	releaseTimeout   = 5 * time.Minute  // sync, canary steps and the public route
	scaleTimeout     = 2 * time.Minute
	logStreamTimeout = 60 * time.Second
	metricsTimeout   = 4 * time.Minute // the cells record the series every minute and the core federates it
	// The waits of the deploying journeys (app-lifecycle, cli, mcp-platform, webhooks) that
	// read a cluster poll at this pace: each read starts kubectl, and at 2 s (b3a890a to
	// 7061e8b) the staging host ran out of memory and IO in every validate, so it stays at 5 s
	// until that is understood.
	pollInterval = 5 * time.Second
	// The waits of app-lifecycle that read the API or the app over HTTP poll at this pace: a
	// request costs the host no process, and at 5 s a wait ended on average 2.5 s after what
	// it waited for, about 40 s of the journey.
	apiPollInterval = 2 * time.Second
	// The requests that check a custom domain still serves after a promote and a rollback
	// come this far apart. They were 5 s apart, 20 s of fixed sleep after each change; the
	// change has landed by then (activeRelease), and four requests still check it holds.
	keepServingInterval = time.Second
	secondSecretName    = "PROBE_BETA"
	firstSecretName     = "PROBE_ALPHA"
	replicasReadyQuery  = "replicas_ready"

	// The custom domain step. The verification record changes with every run and its
	// TTL is one minute, so a resolver can answer the value of the run before for that long.
	dnsTimeout          = 4 * time.Minute
	verifyTimeout       = 5 * time.Minute
	verifyInterval      = 31 * time.Second // the API allows one verification every 30 seconds
	domainActiveTimeout = 2 * time.Minute
	domainServeTimeout  = 3 * time.Minute // the first request makes the edge obtain the certificate
	certificateTimeout  = 3 * time.Minute
	domainGoneTimeout   = 2 * time.Minute

	// The delete step: the API takes the environments off the tenant, and the cells remove
	// what they ran through their GitOps sync.
	projectGoneTimeout = 5 * time.Minute
)

var _ = Describe("App lifecycle", Ordered, Label("live", "dogfood", "app-lifecycle"), func() {
	var (
		ctx     context.Context
		cancel  context.CancelFunc
		env     Env
		engine  *Engine
		target  ProbeTarget
		appURL  string
		buildID string
		// sourceID is the reference step 1's upload answered.
		sourceID string
		// promotedURL is the public URL of the environment step 2b promotes to.
		promotedURL string
	)

	// must fails the journey with the step's own message. The error of a
	// helper already names the request and the answer.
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

	// probeBuild is the build request of the probe app from an uploaded source.
	probeBuild := func(source string) map[string]any {
		return map[string]any{
			"project_id":  target.Name,
			"environment": ProbeEnvironment,
			"commit_sha":  source,
			"apps": []map[string]any{{
				"name": ProbeApp, "type": "server", "runtime": "node",
				"port": ProbePort, "start": "node server.js",
			}},
		}
	}

	// deploy submits a build and waits until its release is the active one.
	deploy := func(step string, request map[string]any) string {
		GinkgoHelper()
		id, err := engine.SubmitBuild(ctx, request)
		must(step+": submit the build", err)
		By(fmt.Sprintf("%s: build %s submitted", step, id))

		must("", WaitFor(ctx, step+": build "+id+" succeeds", buildTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			build, err := engine.GetBuild(ctx, id)
			if err != nil {
				return false, err.Error()
			}
			switch BuildOutcome(build.Status) {
			case "succeeded":
				return true, ""
			case "failed":
				Fail(fmt.Sprintf("%s: build %s ended %s: %s", step, id, build.Status, build.Error))
			}
			return false, "build status " + build.Status
		}))

		must("", WaitFor(ctx, step+": the release of build "+id+" becomes the active one", releaseTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, target.Name, ProbeEnvironment)
			if err != nil {
				return false, err.Error()
			}
			if status.ActiveRelease == nil {
				return false, "no active release, sync " + status.SyncStatus
			}
			if status.ActiveRelease.BuildID != id {
				return false, "the active release is of build " + status.ActiveRelease.BuildID
			}
			appURL = status.URL
			return appURL != "", "the active release has no URL"
		}))
		return id
	}

	// activeRelease waits until a release is the active one of an environment and
	// returns the URL of that environment.
	activeRelease := func(step, releaseID, environment string) string {
		GinkgoHelper()
		var environmentURL string
		must("", WaitFor(ctx, step+": release "+releaseID+" becomes the active one of "+environment, releaseTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			status, err := engine.Status(ctx, target.Name, environment)
			if err != nil {
				return false, err.Error()
			}
			if status.ActiveRelease == nil || status.ActiveRelease.ID != releaseID {
				return false, "not active yet, sync " + status.SyncStatus
			}
			environmentURL = status.URL
			return environmentURL != "", "the active release has no URL"
		}))
		return environmentURL
	}

	// promote promotes from one environment to another, waits until the release it
	// created is the active one there, and returns the URL of that environment.
	promote := func(step, from, to string) string {
		GinkgoHelper()
		releaseID, err := engine.Promote(ctx, target.Name, from, to)
		must(step+": promote "+from+" to "+to, err)
		By(step + ": release " + releaseID + " created")
		return activeRelease(step, releaseID, to)
	}

	BeforeAll(func() {
		ctx, cancel = context.WithTimeout(context.Background(), journeyBudget)
		DeferCleanup(func() { cancel() })
		env = DefaultEnv()
		jwt, err := LoadJWT(env)
		Expect(err).ToNot(HaveOccurred(), "the validation identity's token")
		Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health before the journey")
		engine = NewEngine(env, jwt)
	})

	It("step 1: deploys an app from a source upload and serves it on its public URL", func() {
		var err error
		target, err = engine.EnsureProject(ctx, ProbeProject)
		must("step 1: create the project "+ProbeProject, err)
		if target.Reused {
			By("step 1: the plan refused a second project; deploying to " + target.Name + ", the one the tenant has")
		}

		manifest, err := ProbeAppManifest(target.Name)
		must("step 1: read the app's manifest", err)
		bundle, err := ProbeAppBundle(target.Name)
		must("step 1: bundle the app", err)
		sourceID, err = engine.UploadSource(ctx, manifest, bundle)
		must("step 1: upload the source", err)
		By("step 1: source " + sourceID + " uploaded")

		buildID = deploy("step 1", probeBuild(sourceID))

		must("", WaitFor(ctx, "step 1: GET "+appURL+"/health answers 200", releaseTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			status, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return false, err.Error()
			}
			return status == http.StatusOK, fmt.Sprintf("HTTP %d", status)
		}))
	})

	// The tenant egress policy (getloopscale/loop-runtime#665 and #666), seen from inside the
	// app's own pod: HTTPS to the internet and the platform's database entry open; mail
	// ports, the instance metadata address and the VPC (the database pooler, at the address
	// LOOP_RUNTIME_DOGFOOD_POOLER_TARGET names) dropped. A dropped connection times out, which is
	// what a NetworkPolicy does; a refused one means a host answered, so the policy let
	// it through.
	It("step 1b: the app reaches the internet over HTTPS and nothing private", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 1b needs the app of step 1")
		dial := func(host string, port int, useTLS bool) DialAnswer {
			GinkgoHelper()
			answer, err := ProbeDial(ctx, env.HTTPClient, appURL, host, port, useTLS)
			must(fmt.Sprintf("step 1b: ask the app to dial %s:%d", host, port), err)
			By(fmt.Sprintf("step 1b: %s:%d from the app: %s", host, port, answer))
			return answer
		}

		Expect(dial("example.com", 443, true).Connected).To(BeTrue(),
			"an app must complete a TLS handshake with a public host on 443")

		if entry := os.Getenv(DatabaseEntryEnv); entry != "" {
			host, port, err := SplitHostPort(entry)
			must("step 1b: read "+DatabaseEntryEnv, err)
			Expect(dial(host, port, false).Connected).To(BeTrue(),
				"an app must reach the platform's database entry "+entry)
		}

		poolerTarget := os.Getenv(PoolerTargetEnv)
		poolerHost, poolerPort, err := PoolerAddress(ctx, HostKubectl, os.Getenv(EdgeFleetContextEnv), poolerTarget)
		must("step 1b: where the database pooler sits inside the network ("+poolerTarget+")", err)

		blocked := []struct {
			host string
			port int
			what string
		}{
			{"smtp.gmail.com", 25, "mail on port 25"},
			{"smtp.gmail.com", 587, "mail submission on port 587"},
			{"169.254.169.254", 80, "the instance metadata address"},
			{poolerHost, poolerPort, "the database pooler inside the VPC (" + poolerTarget + ")"},
		}
		// Each dropped dial waits out the app's connect timeout, so they run side by side.
		targets := make([]DialTarget, len(blocked))
		for i, b := range blocked {
			targets[i] = DialTarget{Host: b.host, Port: b.port}
		}
		answers, err := ProbeDials(ctx, env.HTTPClient, appURL, targets)
		must("step 1b: ask the app to dial the addresses its egress policy drops", err)
		for i, b := range blocked {
			By(fmt.Sprintf("step 1b: %s:%d from the app: %s", b.host, b.port, answers[i]))
			Expect(answers[i].TimedOut()).To(BeTrue(), "the tenant egress policy must drop %s (%s:%d); the app saw: %s",
				b.what, b.host, b.port, answers[i])
		}
	})

	// The app's public route counts requests per client (getloopscale/loop-runtime#677): the
	// cell's rate-limit middleware admits a burst of 200 and 100 a second after it, per
	// Traefik pod. The step sends rounds of 1000 until Traefik refuses some, at most 5, and
	// doubles the requests in flight after a round slower than twice the pods' average. A
	// client that never got there fails as a slow client, not as a missing limit. The app
	// never answers 429 itself.
	It("step 1c: the app's public route refuses a client past its rate limit, then serves it again", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 1c needs the app of step 1")
		// Each Traefik pod of the cell counts the client on its own (#1916), so the rate the
		// step must pass depends on how many run. A loaded host slows every request, and the
		// step then keeps more of them in flight instead of sending for longer.
		_, cell, err := RolloutReplicas(ctx, HostKubectl, CellContexts(),
			TenantNamespace(target.TenantID, target.Name, ProbeEnvironment), target.Name+"-"+ProbeApp)
		must("step 1c: find the cell that serves the app", err)
		pods, err := RateLimitPods(ctx, HostKubectl, cell)
		must("step 1c: count the Traefik pods of "+cell, err)
		needed := RateLimitProbeRate(pods)
		const rounds, perRound = 5, 1000
		workers := 128
		total := map[int]int{}
		fastest := 0.0
		started := time.Now()
		for round := 1; round <= rounds && total[http.StatusTooManyRequests] == 0; round++ {
			roundStarted := time.Now()
			statuses, err := BurstApp(ctx, env.HTTPClient, appURL, "/health", perRound, workers)
			must(fmt.Sprintf("step 1c: round %d of %d requests to %s/health", round, perRound, appURL), err)
			rate := float64(perRound) / time.Since(roundStarted).Seconds()
			fastest = max(fastest, rate)
			By(fmt.Sprintf("step 1c: round %d, %d workers, %.0f a second (%.0f needed for %d Traefik pods): %v", round, workers, rate, needed, pods, statuses))
			for status, n := range statuses {
				total[status] += n
			}
			workers = NextBurstWorkers(workers, rate, needed)
		}
		sent := 0
		for _, n := range total {
			sent += n
		}
		rate := float64(sent) / time.Since(started).Seconds()
		By(fmt.Sprintf("step 1c: %d requests at %.0f a second: %v", sent, rate, total))
		if total[http.StatusTooManyRequests] == 0 && fastest < needed {
			Fail(fmt.Sprintf("step 1c: the client reached %.0f a second at most, under the %.0f that %d Traefik pods refuse; the step proves nothing about the limiter on this host", fastest, needed, pods))
		}
		Expect(total[http.StatusTooManyRequests]).To(BeNumerically(">", 0),
			"the route admitted %d requests from one client, the fastest round at %.0f a second over %d Traefik pods; the rate limit is not on it", sent, fastest, pods)
		Expect(total[http.StatusOK]).To(BeNumerically(">=", 200), "the route must admit at least its burst of 200")
		Expect(total[http.StatusOK]+total[http.StatusTooManyRequests]).To(Equal(sent),
			"every request must be answered or refused for the rate: %v", total)

		must("", WaitFor(ctx, "step 1c: GET "+appURL+"/health answers 200 again", 30*time.Second, 2*time.Second, func(ctx context.Context) (bool, string) {
			status, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return false, err.Error()
			}
			return status == http.StatusOK, fmt.Sprintf("HTTP %d", status)
		}))
	})

	It("step 1d: the app's public route refuses a body over the cap with 413 and streams a response as it is written", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 1d needs the app of step 1")
		// The route's body-limit middleware caps the body at the plan's app_request_body_mb,
		// 32 MiB on every plan (migration 000082, #678). The probe announces 64 MiB and sends
		// it until the edge answers: Traefik refuses on the length, before the body, but on
		// staging the emulated load balancer in front of it reads the whole body first.
		status, err := ProbeOversizedBody(ctx, appURL, "/size", 64<<20, nil)
		must("step 1d: POST "+appURL+"/size announcing 64 MiB", err)
		Expect(status).To(Equal(http.StatusRequestEntityTooLarge), "a body over the cap reached past the edge (HTTP %d)", status)

		got, err := ProbeBodySize(ctx, env.HTTPClient, appURL, 1<<20)
		must("step 1d: POST "+appURL+"/size with 1 MiB", err)
		Expect(got).To(Equal(1<<20), "a body under the cap must reach the app whole")

		// Three events two seconds apart: a response held until it ends delivers the first
		// after four seconds, together with the last.
		timing, err := ProbeStream(ctx, env.HTTPClient, appURL, 3, 2*time.Second)
		must("step 1d: GET "+appURL+"/stream", err)
		By(fmt.Sprintf("step 1d: first event after %s, last after %s", timing.First, timing.Last))
		Expect(timing.Events).To(Equal(3))
		Expect(timing.First).To(BeNumerically("<", 2*time.Second), "the first event waited for the stream to end: the response is buffered")
		Expect(timing.Last-timing.First).To(BeNumerically(">=", 3*time.Second), "the events arrived together")

		// The object as the cell stored it: a cell whose Middleware CRD predates Traefik
		// v3.8.0 drops disableResponseBuffer without an error, and only this read shows it.
		namespace := TenantNamespace(target.TenantID, target.Name, ProbeEnvironment)
		limit, cell, err := AppBodyLimit(ctx, HostKubectl, CellContexts(), namespace, target.Name+"-"+ProbeApp)
		must("step 1d: read the body-limit Middleware of "+target.Name+"-"+ProbeApp, err)
		By(fmt.Sprintf("step 1d: %s stores %+v", cell, limit))
		Expect(limit.DisableResponseBuffer).To(BeTrue(), "the Middleware on %s has no disableResponseBuffer: its CRD dropped it and responses are buffered", cell)
		Expect(limit.DisableRequestBuffer).To(BeFalse())
		Expect(limit.MaxRequestBodyBytes).To(Equal(int64(32 << 20)))
	})

	It("step 2: delivers two secrets of one app after a redeploy of the same image", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 2 needs the build of step 1")
		before, err := CoreSecretCopies(ctx, HostKubectl, target.TenantID)
		must("step 2: list the secret copies of the tenant on core", err)
		digests := map[string]string{}
		for _, name := range []string{firstSecretName, secondSecretName} {
			value, err := NewSecretValue()
			must("step 2: generate the value of "+name, err)
			digests[name] = SecretDigest(value)
			must("step 2: set the secret "+name, engine.SetSecret(ctx, target.Name, ProbeEnvironment, ProbeApp, name, value))
		}

		// The cell resolves each value through the broker webhook from the API's store, so
		// setting a secret writes no copy of it on core (#1402). Copies an older API left for
		// this tenant may still be there; only one this round created or rewrote fails.
		after, err := CoreSecretCopies(ctx, HostKubectl, target.TenantID)
		must("step 2: list the secret copies of the tenant on core", err)
		Expect(SecretCopiesWrittenSince(before, after)).To(BeEmpty(), "setting a secret wrote a copy of its value on core")

		// The redeploy is the app's first canary. The platform renders the plan's pauses at
		// the environment's share of them (full on preprod, shorter on staging), and the
		// Rollout must have taken each pause for about as long as it declares: arriving at
		// ACTIVE alone would pass with the pauses skipped or with a share the API ignored.
		// The deploy returns once the release is ACTIVE, after the canary, so the Rollout is
		// watched from before the deploy on: its status is the record of the canary, and its
		// Events are best effort (#1962).
		rawPercent := os.Getenv(CanaryPausePercentEnv)
		percent, err := strconv.Atoi(rawPercent)
		if err != nil || percent < 1 || percent > 100 {
			Fail(fmt.Sprintf("step 2: %s=%q, want the platform's canary pause share from 1 to 100", CanaryPausePercentEnv, rawPercent))
		}
		namespace := TenantNamespace(target.TenantID, target.Name, ProbeEnvironment)
		rollout := target.Name + "-" + ProbeApp
		_, cell, err := RolloutReplicas(ctx, HostKubectl, CellContexts(), namespace, rollout)
		must("step 2: find the cell that runs Rollout "+namespace+"/"+rollout, err)
		steps, err := RolloutCanarySteps(ctx, HostKubectl, cell, namespace, rollout)
		must("step 2: read the canary steps of Rollout "+namespace+"/"+rollout, err)
		watchCtx, stopWatch := context.WithTimeout(ctx, buildTimeout+releaseTimeout)
		defer stopWatch()
		canary := WatchRolloutCanary(watchCtx, HostKubectlStream, cell, namespace, rollout, len(steps))

		// The source did not change, so this build reuses the image: the pods
		// roll only because the release does.
		deploy("step 2", map[string]any{"redeploy_of": buildID})

		for _, name := range []string{firstSecretName, secondSecretName} {
			want := digests[name]
			must("", WaitFor(ctx, "step 2: the app reads "+name+" with the value just set", releaseTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
				answer, err := ProbeVariable(ctx, env.HTTPClient, appURL, name)
				if err != nil {
					return false, err.Error()
				}
				if !answer.Present || answer.SHA256 == nil {
					return false, "present=false: the variable is not set in the app"
				}
				if *answer.SHA256 != want {
					return false, "present=true with the digest of another value: the app runs with an older secret"
				}
				return true, ""
			}))
		}

		completions, err := canary.Wait()
		must(fmt.Sprintf("step 2: Rollout %s/%s reaches the last of its %d canary steps", namespace, rollout, len(steps)), err)
		stepsAfter, err := RolloutCanarySteps(ctx, HostKubectl, cell, namespace, rollout)
		must("step 2: read the canary steps of Rollout "+namespace+"/"+rollout+" after the deploy", err)
		if len(stepsAfter) != len(steps) {
			Fail(fmt.Sprintf("step 2: the canary had %d steps before the deploy and has %d after it", len(steps), len(stepsAfter)))
		}
		steps = stepsAfter
		By(fmt.Sprintf("step 2: canary steps %+v completed at %v", steps, completions))
		must(fmt.Sprintf("step 2: the canary of %s/%s takes the plan's pauses at %d%%", namespace, rollout, percent),
			CheckCanaryPauses(steps, completions, percent))
	})

	// The platform stores one object per archive and tenant. A second upload of the same
	// bytes records the reference again and resolves to the object the first one stored;
	// an upload that stored the archive again would give its build a new object id, the
	// id of the publish that wrote it.
	It("step 2a: a second upload of the same source reuses the archive the first one stored", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 2a needs the build of step 1")
		buildContext := os.Getenv(BuildContextEnv)
		first, err := BuildSourceOf(ctx, HostKubectl, buildContext, buildID)
		must("step 2a: read the source archive of build "+buildID, err)
		By(fmt.Sprintf("step 2a: build %s downloaded object %s of archive %s", buildID, first.Object, first.Digest))

		manifest, err := ProbeAppManifest(target.Name)
		must("step 2a: read the app's manifest", err)
		bundle, err := ProbeAppBundle(target.Name)
		must("step 2a: bundle the app", err)
		again, err := engine.UploadSource(ctx, manifest, bundle)
		must("step 2a: upload the same source again", err)
		Expect(again).To(Equal(sourceID), "the same bytes must answer the same source reference")
		Expect(again).To(Equal("ch-"+first.Digest), "the reference must name the digest build %s downloaded", buildID)

		secondBuild := deploy("step 2a", probeBuild(again))
		Expect(secondBuild).ToNot(Equal(buildID), "the second upload must get a build of its own")
		second, err := BuildSourceOf(ctx, HostKubectl, buildContext, secondBuild)
		must("step 2a: read the source archive of build "+secondBuild, err)
		Expect(second).To(Equal(first),
			"build %s must download the object build %s did; a new object means the second upload stored the archive again", secondBuild, buildID)
	})

	It("step 2b: a promoted app reads the target environment's secrets and not the source's", func() {
		Expect(buildID).ToNot(BeEmpty(), "step 2b needs the build of step 1")
		// Only the first secret exists in the target, with a value of its own, set
		// before the promote creates the environment.
		value, err := NewSecretValue()
		must("step 2b: generate the value of "+firstSecretName, err)
		must("step 2b: set the secret "+firstSecretName+" in "+PromotedEnvironment,
			engine.SetSecret(ctx, target.Name, PromotedEnvironment, ProbeApp, firstSecretName, value))

		promotedURL = promote("step 2b", ProbeEnvironment, PromotedEnvironment)

		must("", WaitFor(ctx, "step 2b: the promoted app reads "+firstSecretName+" with the target's value and no "+secondSecretName, releaseTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			own, err := ProbeVariable(ctx, env.HTTPClient, promotedURL, firstSecretName)
			if err != nil {
				return false, err.Error()
			}
			if !own.Present || own.SHA256 == nil {
				return false, firstSecretName + " is not set in the promoted app"
			}
			if *own.SHA256 != SecretDigest(value) {
				return false, firstSecretName + " has another value than the target's"
			}
			foreign, err := ProbeVariable(ctx, env.HTTPClient, promotedURL, secondSecretName)
			if err != nil {
				return false, err.Error()
			}
			return !foreign.Present, secondSecretName + " of " + ProbeEnvironment + " reached the promoted app"
		}))
	})

	// Network isolation between environments, and so between tenants: every environment of
	// every tenant is a namespace of its own, and the policies the environment operator puts
	// there name no tenant. So the step first checks that the namespace of step 2b denies all
	// by default and admits ingress from Traefik alone, which makes what it then sees from
	// one namespace hold for any other tenant's. Then, from inside the app of step 1, the
	// promoted app's pods, its Service address and its Service name are dropped (a timeout,
	// the way a NetworkPolicy refuses), while its public URL, the legitimate path, answers.
	// Step 1b already showed that the app's own dials leave the pod.
	// It passes only on a cluster that enforces NetworkPolicy (getloopscale/infra-modules#66).
	It("step 2c: an app reaches another environment's app only through its public URL", func() {
		Expect(target.TenantID).ToNot(BeEmpty(), "step 2c needs the project of step 1")
		Expect(promotedURL).ToNot(BeEmpty(), "step 2c needs the promoted app of step 2b")
		rollout := target.Name + "-" + ProbeApp
		other, err := InClusterAddresses(ctx, HostKubectl, CellContexts(), TenantNamespace(target.TenantID, target.Name, PromotedEnvironment), rollout)
		must("step 2c: the in-cluster addresses of the promoted app", err)

		policies, err := ReadNamespacePolicies(ctx, HostKubectl, other.Cell, other.Namespace)
		must("step 2c: the NetworkPolicies of "+other.Namespace, err)
		Expect(policies.DenyAll).To(BeTrue(), "step 2c: %s has no default deny policy", other.Namespace)
		Expect(policies.IngressFrom).To(Equal([]string{"namespace traefik"}),
			"step 2c: the policies of %s admit ingress from more than Traefik", other.Namespace)

		// The controls: the promoted app is up and serves on its public URL.
		status, err := CallApp(ctx, env.HTTPClient, promotedURL, "/health")
		must("step 2c: call the promoted app on its public URL", err)
		Expect(status).To(Equal(http.StatusOK), "step 2c: the promoted app answers on %s", promotedURL)

		blocked := []struct {
			host string
			what string
		}{
			{other.ServiceIP, "the promoted app's Service address"},
			{other.ServiceDNSName(), "the promoted app's Service name"},
		}
		for _, ip := range other.PodIPs {
			blocked = append(blocked, struct {
				host string
				what string
			}{ip, "a pod of the promoted app"})
		}
		// Each dropped dial waits out the app's connect timeout, so they run side by side.
		targets := make([]DialTarget, len(blocked))
		for i, b := range blocked {
			targets[i] = DialTarget{Host: b.host, Port: ProbePort}
		}
		answers, err := ProbeDials(ctx, env.HTTPClient, appURL, targets)
		must("step 2c: ask the app to dial the promoted app's addresses", err)
		for i, b := range blocked {
			By(fmt.Sprintf("step 2c: %s:%d from the app of %s: %s", b.host, ProbePort, ProbeEnvironment, answers[i]))
			Expect(answers[i].TimedOut()).To(BeTrue(), "step 2c: the network must drop %s (%s:%d) from another namespace; the app saw: %s",
				b.what, b.host, ProbePort, answers[i])
		}
	})

	It("step 3: scales the running Rollout through the API", func() {
		Expect(target.TenantID).ToNot(BeEmpty(), "step 3 needs the project of step 1")
		namespace := TenantNamespace(target.TenantID, target.Name, ProbeEnvironment)
		rollout := target.Name + "-" + ProbeApp
		// Back to one replica whatever happens, so a failed run does not leave
		// the tenant at its plan's ceiling. The failure of the step stands.
		DeferCleanup(func() {
			restore, cancelRestore := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancelRestore()
			if err := engine.Scale(restore, target.Name, ProbeEnvironment, ProbeApp, 1); err != nil {
				GinkgoWriter.Printf("cleanup: could not scale %s back to 1 replica: %v\n", target.Name, err)
			}
		})
		for _, replicas := range []int{2, 1} {
			step := fmt.Sprintf("step 3: scale to %d", replicas)
			must(step, engine.Scale(ctx, target.Name, ProbeEnvironment, ProbeApp, replicas))
			must("", WaitFor(ctx, fmt.Sprintf("%s: spec.replicas of Rollout %s/%s is %d", step, namespace, rollout, replicas), scaleTimeout, pollInterval, func(ctx context.Context) (bool, string) {
				got, cell, err := RolloutReplicas(ctx, HostKubectl, CellContexts(), namespace, rollout)
				if err != nil {
					return false, err.Error()
				}
				return got == replicas, fmt.Sprintf("spec.replicas is %d on %s", got, cell)
			}))
		}
	})

	It("step 4: returns a line the app logged on the runtime log stream", func() {
		Expect(appURL).ToNot(BeEmpty(), "step 4 needs the app of step 1")
		marker, err := NewSecretValue()
		must("step 4: generate the marker", err)
		marker = "mk-" + marker[:24]
		sent := time.Now()
		status, err := CallApp(ctx, env.HTTPClient, appURL, "/health?marker="+marker)
		must("step 4: call the app with the marker", err)
		Expect(status).To(Equal(http.StatusOK), "step 4: the app answers the marked request")

		last := "the stream was not opened"
		must("", WaitFor(ctx, "step 4: the line with marker "+marker+" arrives on GET /projects/"+target.Name+"/logs/stream", logStreamTimeout, 2*time.Second, func(ctx context.Context) (bool, string) {
			// One stream at a time, each for at most 20 s: a stream that
			// stays open without the line must not use the whole minute
			// on a connection opened before the line was ingested.
			streamCtx, cancelStream := context.WithTimeout(ctx, 20*time.Second)
			defer cancelStream()
			// The window opens just before the marked request: step 1c may have logged
			// thousands of lines in the minutes before, and the stream pages through
			// them first.
			found, err := engine.LogStreamHas(streamCtx, target.Name, ProbeEnvironment, LogStreamLookback(sent, time.Now()), marker)
			if err != nil {
				last = err.Error()
			} else if !found {
				last = "the stream answered 200 without the line"
			}
			return found, last
		}))
	})

	It("step 5: answers the app's ready replicas on the metrics endpoint", func() {
		must("", WaitFor(ctx, "step 5: GET /projects/"+target.Name+"/metrics?signal="+replicasReadyQuery+"&range=1h answers status ok with a ready count", metricsTimeout, 10*time.Second, func(ctx context.Context) (bool, string) {
			series, err := engine.Metric(ctx, target.Name, replicasReadyQuery, "1h")
			if err != nil {
				return false, err.Error()
			}
			if !strings.EqualFold(series.Status, "ok") {
				return false, fmt.Sprintf("status %q, hint %q", series.Status, series.CollectingHint)
			}
			if len(series.Data) == 0 {
				return false, "status ok with no data point"
			}
			latest := series.Data[len(series.Data)-1].V
			return latest >= 1, fmt.Sprintf("the latest ready count is %v", latest)
		}))
	})

	It("step 5b: answers the memory the app uses and its limit on the metrics endpoint", func() {
		for _, signal := range []string{"memory_usage", "memory_limit"} {
			must("", WaitFor(ctx, "step 5b: GET /projects/"+target.Name+"/metrics?signal="+signal+"&range=1h answers status ok with a positive value", metricsTimeout, 10*time.Second, func(ctx context.Context) (bool, string) {
				series, err := engine.Metric(ctx, target.Name, signal, "1h")
				if err != nil {
					return false, err.Error()
				}
				if !strings.EqualFold(series.Status, "ok") || len(series.Data) == 0 {
					return false, fmt.Sprintf("status %q with %d data points, hint %q", series.Status, len(series.Data), series.CollectingHint)
				}
				latest := series.Data[len(series.Data)-1].V
				return latest > 0, fmt.Sprintf("the latest %s is %v", signal, latest)
			}))
		}
	})

	It("step 6: autoscales on CPU and memory the cell can read", func() {
		Expect(target.TenantID).ToNot(BeEmpty(), "step 6 needs the project of step 1")
		namespace := TenantNamespace(target.TenantID, target.Name, ProbeEnvironment)
		hpa := target.Name + "-" + ProbeApp
		// Back to one fixed replica, so the next run starts from the same scale.
		DeferCleanup(func() {
			restore, cancelRestore := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancelRestore()
			if err := engine.Scale(restore, target.Name, ProbeEnvironment, ProbeApp, 1); err != nil {
				GinkgoWriter.Printf("cleanup: could not scale %s back to 1 fixed replica: %v\n", target.Name, err)
			}
		})
		must("step 6: save a range of 1 to 2 replicas", engine.Autoscale(ctx, target.Name, ProbeEnvironment, ProbeApp, 1, 2, 80, 80))
		// The HPA has to exist, carry both metrics, and read them: without a
		// metrics API on the cell it reports FailedGetResourceMetric for good.
		must("", WaitFor(ctx, fmt.Sprintf("step 6: the HPA %s/%s scales on cpu and memory and reads them", namespace, hpa), metricsTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			state, err := HPAStatus(ctx, HostKubectl, CellContexts(), namespace, hpa)
			if err != nil {
				return false, err.Error()
			}
			metrics := strings.Join(state.Metrics, ",")
			return metrics == "cpu,memory" && state.ScalingActive,
				fmt.Sprintf("metrics %q, ScalingActive=%v (%s) on %s", metrics, state.ScalingActive, state.Reason, state.Cell)
		}))
	})

	It("step 7: serves the app on a custom domain over HTTPS and stops when it is removed", func() {
		setup, ok := CustomDomainFromEnv()
		Expect(ok).To(BeTrue(), "step 7: "+CustomDomainEnv+" names no domain; infra/validate/validate.sh sets it")
		Expect(target.Name).ToNot(BeEmpty(), "step 7 needs the project of step 1")
		domain := setup.Domain
		// Certificates are checked against the system's authorities: a certificate the
		// edge made up for the name fails the request.
		visitor := &http.Client{Timeout: 60 * time.Second}

		gone := func(step string) {
			GinkgoHelper()
			must("", WaitFor(ctx, step, domainGoneTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
				read, err := engine.GetDomain(ctx, domain)
				if IsNotFound(err) {
					return true, ""
				}
				if err != nil {
					return false, err.Error()
				}
				return false, "status " + read.Status
			}))
		}

		// An earlier run that failed half way left the domain behind.
		if _, err := engine.GetDomain(ctx, domain); err == nil {
			must("step 7: remove the domain an earlier run left", engine.DeleteDomain(ctx, domain))
			gone("step 7: the domain an earlier run left is gone")
		} else if !IsNotFound(err) {
			must("step 7: read the domain", err)
		}

		created, err := engine.AddDomain(ctx, domain, target.Name, ProbeApp, ProbeEnvironment)
		must("step 7: add "+domain, err)
		removed := false
		DeferCleanup(func() {
			if removed {
				return
			}
			cleanup, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancelCleanup()
			if err := engine.DeleteDomain(cleanup, domain); err != nil && !IsNotFound(err) {
				GinkgoWriter.Printf("cleanup: could not remove %s: %v\n", domain, err)
			}
		})
		Expect(created.Status).To(Equal("pending_verification"), "step 7: a new domain waits for DNS")
		Expect(created.Verification).ToNot(BeNil(), "step 7: the answer names the verification record")
		Expect(created.Verification.TXTName).To(Equal("_loopscale-verify."+domain), "step 7: the record carries the product's name")
		Expect(created.CNAMETarget).ToNot(BeEmpty(), "step 7: the answer names where the domain points")

		// The dashboard shows the records to create from the list.
		listed, err := engine.ListDomains(ctx)
		must("step 7: list the domains", err)
		var row *DomainRecord
		for i := range listed {
			if listed[i].Domain == domain {
				row = &listed[i]
			}
		}
		Expect(row).ToNot(BeNil(), "step 7: the list has "+domain)
		Expect(row.CNAMETarget).To(Equal(created.CNAMETarget), "step 7: the list names where the domain points")
		Expect(row.Verification).ToNot(BeNil(), "step 7: the list names the verification record of a pending domain")
		Expect(row.Verification.TXTValue).To(Equal(created.Verification.TXTValue))

		dns := DNSZone{BaseURL: CloudflareAPI, Client: visitor, Zone: setup.Zone, TokenFile: setup.TokenFile}
		must("step 7: write the verification record", dns.SetTXTRecord(ctx, setup.Record, created.Verification.TXTValue))
		must("", WaitFor(ctx, "step 7: DNS answers the verification record at "+created.Verification.TXTName, dnsTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			found, err := TXTAnswers(ctx, created.Verification.TXTName, created.Verification.TXTValue)
			if err != nil {
				return false, err.Error()
			}
			return found, "the lookup does not answer this run's value yet"
		}))

		must("", WaitFor(ctx, "step 7: the API verifies "+domain, verifyTimeout, verifyInterval, func(ctx context.Context) (bool, string) {
			verified, err := engine.VerifyDomain(ctx, domain)
			if err != nil {
				return false, err.Error()
			}
			return verified.Status != "pending_verification", "status " + verified.Status + ": " + verified.VerificationError
		}))
		must("", WaitFor(ctx, "step 7: "+domain+" becomes active", domainActiveTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			read, err := engine.GetDomain(ctx, domain)
			if err != nil {
				return false, err.Error()
			}
			if read.Status == "failed" {
				Fail("step 7: " + domain + " ended failed")
			}
			return read.Status == "active", "status " + read.Status
		}))

		must("", WaitFor(ctx, "step 7: GET https://"+domain+"/health answers 200 with a valid certificate", domainServeTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			status, err := CallApp(ctx, visitor, "https://"+domain, "/health")
			if err != nil {
				return false, err.Error()
			}
			return status == http.StatusOK, fmt.Sprintf("HTTP %d", status)
		}))

		// The fleet that serves custom domains in production runs here too, behind no public
		// address. It has to know the host and reach its cell like the public edge does.
		fleetContext := os.Getenv(EdgeFleetContextEnv)
		Expect(fleetContext).ToNot(BeEmpty(), "step 7: "+EdgeFleetContextEnv+" names no cluster; infra/validate/validate.sh sets it")
		must("", WaitFor(ctx, "step 7: the loop-edge fleet on "+fleetContext+" serves https://"+domain+"/health", domainServeTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			status, err := RequestThroughFleet(ctx, fleetContext, domain, "/health")
			if err != nil {
				return false, err.Error()
			}
			return status == http.StatusOK, fmt.Sprintf("HTTP %d", status)
		}))

		must("", WaitFor(ctx, "step 7: the API records the certificate of "+domain, certificateTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			read, err := engine.GetDomain(ctx, domain)
			if err != nil {
				return false, err.Error()
			}
			if read.TLS == nil {
				return false, "no certificate recorded"
			}
			if read.TLS.Status != "issued" || read.TLS.ExpiresAt == nil {
				return false, "tls status " + read.TLS.Status
			}
			return read.TLS.ExpiresAt.After(time.Now()), "the recorded certificate expired at " + read.TLS.ExpiresAt.String()
		}))

		// Step 6 left one replica saved here, and the build declares none, which
		// means two.
		keepsDomainAndScale := func(change string) {
			GinkgoHelper()
			for range 4 {
				status, err := CallApp(ctx, visitor, "https://"+domain, "/health")
				must("step 7: GET https://"+domain+"/health after "+change, err)
				Expect(status).To(Equal(http.StatusOK), "step 7: "+domain+" still serves after "+change)
				time.Sleep(keepServingInterval)
			}
			replicas, _, err := RolloutReplicas(ctx, HostKubectl, CellContexts(),
				TenantNamespace(target.TenantID, target.Name, ProbeEnvironment), target.Name+"-"+ProbeApp)
			must("step 7: read the Rollout after "+change, err)
			Expect(replicas).To(Equal(1), "step 7: the scale saved in "+ProbeEnvironment+" survives "+change)
		}

		// The other environment has no domain and no saved scale.
		promote("step 7", PromotedEnvironment, ProbeEnvironment)
		keepsDomainAndScale("a promote to its environment")

		// The release before the promoted one is of step 2, older than the domain
		// and the saved scale.
		olderID, err := engine.Rollback(ctx, target.Name, ProbeEnvironment)
		must("step 7: roll "+ProbeEnvironment+" back", err)
		activeRelease("step 7", olderID, ProbeEnvironment)
		keepsDomainAndScale("a rollback to a release older than the domain")

		must("step 7: remove "+domain, engine.DeleteDomain(ctx, domain))
		removed = true
		gone("step 7: " + domain + " is gone from the API")
		must("", WaitFor(ctx, "step 7: https://"+domain+" stops serving the app", domainGoneTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			status, err := CallApp(ctx, visitor, "https://"+domain, "/health")
			if err != nil {
				return true, ""
			}
			return status != http.StatusOK, "still HTTP 200"
		}))
	})

	// An app that fills its disk is evicted alone (getloopscale/loop-runtime#671). With two
	// replicas, one writes past its /tmp bound: the kubelet evicts that pod for ephemeral
	// storage, and the other stays Running without a restart and answers on the app's URL.
	It("step 7b: an app that fills its disk is evicted alone and its neighbour keeps serving", func() {
		Expect(target.TenantID).ToNot(BeEmpty(), "step 7b needs the project of step 1")
		namespace := TenantNamespace(target.TenantID, target.Name, ProbeEnvironment)
		app := target.Name + "-" + ProbeApp
		// The app runs at the priority of its tenant's plan, whichever path rendered it last:
		// the deploy, the domain of step 7 or the scale below (getloopscale/loop-runtime#682).
		// Each renders the pod template the same way, so the scale starts a pod and restarts none.
		wantClass, err := TenantPriorityClass(ctx, HostKubectl, "core", target.TenantID)
		must("step 7b: read the tenant's plan", err)
		_, cellBefore, err := RolloutReplicas(ctx, HostKubectl, CellContexts(), namespace, app)
		must("step 7b: find the cell of "+app, err)
		running, err := AppPods(ctx, HostKubectl, cellBefore, namespace, app)
		must("step 7b: read the pods before the scale", err)
		var kept []PodState
		for _, p := range running {
			if p.Phase == "Running" {
				kept = append(kept, p)
			}
		}
		Expect(kept).ToNot(BeEmpty(), "step 7b: no pod of %s runs before the scale", app)

		// Step 7 has just removed a custom domain, and the Application may still be syncing it.
		// One request is enough: the API syncs once that operation ends, within the request or
		// from its queue (getloopscale/loop-runtime#686), and the pods below prove it applied.
		scaled, err := engine.ScaleAnswer(ctx, target.Name, ProbeEnvironment, ProbeApp, 2)
		must("step 7b: scale to 2", err)
		By("step 7b: the scale answered " + scaled)
		Expect(scaled).To(BeElementOf("applied", "no_change", "queued"), "step 7b: a running app must take the scale")
		var cell string
		var before []PodState
		must("", WaitFor(ctx, "step 7b: two pods of "+app+" running", scaleTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			_, found, err := RolloutReplicas(ctx, HostKubectl, CellContexts(), namespace, app)
			if err != nil {
				return false, err.Error()
			}
			cell = found
			pods, err := AppPods(ctx, HostKubectl, cell, namespace, app)
			if err != nil {
				return false, err.Error()
			}
			before = before[:0]
			for _, p := range pods {
				if p.Phase == "Running" {
					before = append(before, p)
				}
			}
			return len(before) == 2, fmt.Sprintf("%d running", len(before))
		}))
		By(fmt.Sprintf("step 7b: pods %s on %s and %s on %s", before[0].Name, before[0].Node, before[1].Name, before[1].Node))
		for _, p := range before {
			Expect(p.PriorityClass).To(Equal(wantClass), "step 7b: pod %s runs at %q, not at the class of its tenant's plan", p.Name, p.PriorityClass)
		}
		for _, k := range kept {
			Expect(before).To(ContainElement(HaveField("Name", k.Name)),
				"step 7b: the scale replaced pod %s: the scale rendered another pod template and restarted the app", k.Name)
		}

		// Past the 512Mi /tmp bound (api/internal/manifests AppTmpSizeLimit).
		filled, err := ProbeFill(ctx, env.HTTPClient, appURL, 700)
		must("step 7b: ask the app to write 700 MiB to /tmp", err)
		By("step 7b: " + filled + " writes 700 MiB to /tmp")
		var neighbour PodState
		for _, p := range before {
			if p.Name != filled {
				neighbour = p
			}
		}
		Expect(neighbour.Name).ToNot(BeEmpty(), "step 7b: %s is not one of the two running pods", filled)

		must("", WaitFor(ctx, "step 7b: "+filled+" is evicted for ephemeral storage", 3*time.Minute, pollInterval, func(ctx context.Context) (bool, string) {
			pods, err := AppPods(ctx, HostKubectl, cell, namespace, app)
			if err != nil {
				return false, err.Error()
			}
			for _, p := range pods {
				if p.Name == filled {
					return p.EvictedForDisk(), fmt.Sprintf("%s is %s %s: %s", p.Name, p.Phase, p.Reason, p.Message)
				}
			}
			return false, filled + " is gone without an eviction seen"
		}))

		pods, err := AppPods(ctx, HostKubectl, cell, namespace, app)
		must("step 7b: read the pods after the eviction", err)
		var after *PodState
		for i := range pods {
			if pods[i].Name == neighbour.Name {
				after = &pods[i]
			}
		}
		Expect(after).ToNot(BeNil(), "step 7b: the neighbour %s is gone", neighbour.Name)
		Expect(after.Phase).To(Equal("Running"), "step 7b: the neighbour %s left Running", neighbour.Name)
		Expect(after.Restarts).To(Equal(neighbour.Restarts), "step 7b: the neighbour %s restarted", neighbour.Name)
		status, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
		must("step 7b: GET /health after the eviction", err)
		Expect(status).To(Equal(http.StatusOK), "step 7b: the app stopped answering after one pod was evicted")
	})

	It("step 8: deleting the project stops its app in every cell and takes its URL down", func() {
		Expect(target.TenantID).ToNot(BeEmpty(), "step 8 needs the project of step 1")
		Expect(appURL).ToNot(BeEmpty(), "step 8 needs the URL of step 1")
		Expect(CellContexts()).ToNot(BeEmpty(), "step 8: set "+CellContextsEnv+" to the kubectl contexts of the cells")
		namespace := TenantNamespace(target.TenantID, target.Name, ProbeEnvironment)
		rollout := target.Name + "-" + ProbeApp

		must("step 8: delete the project "+target.Name,
			engine.DeleteProject(ctx, target.Name))

		must("", WaitFor(ctx, "step 8: no cell runs Rollout "+namespace+"/"+rollout, projectGoneTimeout, pollInterval, func(ctx context.Context) (bool, string) {
			for _, cell := range CellContexts() {
				out, err := HostKubectl(ctx, "--context", cell, "-n", namespace, "get", "rollouts.argoproj.io", rollout, "--ignore-not-found", "-o", "name")
				if err != nil {
					return false, err.Error()
				}
				if out != "" {
					return false, "still on " + cell
				}
			}
			return true, ""
		}))
		must("", WaitFor(ctx, "step 8: GET "+appURL+"/health no longer answers 200", projectGoneTimeout, apiPollInterval, func(ctx context.Context) (bool, string) {
			status, err := CallApp(ctx, env.HTTPClient, appURL, "/health")
			if err != nil {
				return true, "" // nothing answers for the host any more
			}
			return status != http.StatusOK, "still HTTP 200"
		}))
	})
})
