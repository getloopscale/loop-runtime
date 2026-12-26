// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

//go:build live

// Promote, preview and custom domain through the cell operator. A new account's team is pinned
// to the cell that delivers through the operator (deliveryCell) before it has a project, so every
// environment it ever has is born on that cell and delivered as an EnvironmentRelease, not
// through Argo CD.
//
//  1. Setup: sign up, read the team from the token's tenant_id claim, and pin it to deliveryCell through the admin route before
//     it has a project, so every environment it ever has is born there. Then create the project
//     and the source and target environments, and check the Tenant resource names the cell.
//  2. Deploy version v1 of the probe app to the source. The release is ACTIVE and the URL answers
//     /health; on the cell, the source's EnvironmentRelease is Ready at the revision it holds and
//     renders the source's namespace, one image and a route.
//  3. Promote the source to the target. The target's active release is the promoted one, of the
//     source's build, and the target's URL answers. On the cell, the target's EnvironmentRelease
//     is Ready and its render is the target's own render of the source's build
//     (PromotedRenderProblems): the target's namespace and environment, the source's image and
//     build, the target's own route and none of the source's hosts or domains. The source's
//     EnvironmentRelease keeps its revision.
//  4. Open a preview of the uploaded source and close it. Open: the preview is active, its URL
//     answers, and on the cell its EnvironmentRelease is Ready and renders the preview's own
//     namespace and routes. Close: the API stops listing it as live, its namespace is gone from
//     the cell and its URL stops answering.
//  5. Add the custom domain to the target, write its verification record, verify it, and wait for
//     it to be active and served over HTTPS with a certificate the system trusts, on the public
//     edge and through the loop-edge fleet. On the cell, a higher revision of the target is Ready
//     with the same release and the domain's routes (DomainRenderProblems), the target's
//     Deployments keep their UIDs, and the promoted release stays the active one.
//  6. Rollback keeps the custom domain. With the domain active, deploy v2 to the target, then
//     roll the target back. The release the rollback brings back is the promoted one, which the
//     admin inspection reports SUPERSEDED before the rollback. A watch asks the domain over HTTPS
//     and the target's URL for /version every routeWatchInterval through the deploy and through
//     the rollback, and JudgeRouteSwitch fails the step on any transport error, any status but
//     200, and any answer of the old version to a request sent after the journey saw the new
//     release ACTIVE.
//     After the rollback the domain is still active and v1 answers on it, and a higher revision
//     of the target is Ready with the promoted build and the domain's routes.
//  7. Remove the domain: the API forgets it, a higher revision without the domain is Ready, the
//     Deployments keep the UIDs they had after the rollback, and the domain stops answering.
//
// The domain is a name of its own in usetheo.dev (DeliveryDomainFromEnv): its CNAME to the edge
// and the CNAME of its verification name into the platform's zone are made by hand once, and the
// verification value is written per run in the platform's zone. The journey fails at the start
// when the variables are unset.
//
// At the end, whatever happened, the journey removes the domain and the preview it left, deletes
// the project, asks for the team's deletion and deletes the account's identity, all through the
// API.
//
// Build with: go test -tags=live ./infra/tests/livetest/dogfood/... -args -ginkgo.label-filter=promote-preview-domain
package dogfood

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

const (
	// deliveryCell is the staging cell that delivers through the cell operator.
	deliveryCell = "cell-1"
	// deliveryProject is the account's one project.
	deliveryProject = "promote-journey"
	// promoteSource and promoteTarget are the environments the journey creates.
	promoteSource = "source"
	promoteTarget = "target"
	// previewPullRequest is the pull request number of the journey's preview. The team is new,
	// so no other preview of it holds the number.
	previewPullRequest = 1
	// previewBranch is the branch the preview names.
	previewBranch = "journey-preview"

	// promotePreviewDomainBudget bounds the whole journey: three builds (v1, the preview's and
	// v2), a promote, a rollback, and a domain that waits for DNS and a certificate.
	promotePreviewDomainBudget = 55 * time.Minute
	// deliveredPoll is how often every wait of the journey looks again.
	deliveredPoll = 5 * time.Second
	// deliveredBuildTimeout bounds a build: a first build pulls the base image.
	deliveredBuildTimeout = 12 * time.Minute
	// deliveredActiveTimeout bounds the wait for a release to be ACTIVE and its URL to answer.
	deliveredActiveTimeout = 5 * time.Minute
	// deliveredSettleTimeout bounds the wait for the cell's EnvironmentRelease to be Ready at
	// the revision the journey looks for.
	deliveredSettleTimeout = 5 * time.Minute
	// previewOpenTimeout bounds a preview from its request to its URL answering: it builds.
	previewOpenTimeout = 15 * time.Minute
	// deliveredGoneTimeout bounds the wait for something removed to be gone.
	deliveredGoneTimeout = 3 * time.Minute
	// domainRecordTimeout bounds the wait for DNS to answer the run's verification value.
	domainRecordTimeout = 4 * time.Minute
	// domainVerifyTimeout bounds the verification, asked every domainVerifyInterval: the API
	// allows one verification of a domain every 30 seconds.
	domainVerifyTimeout  = 5 * time.Minute
	domainVerifyInterval = 31 * time.Second
	// domainActivationTimeout bounds the wait for a verified domain to be active.
	domainActivationTimeout = 2 * time.Minute
	// domainServingTimeout bounds the wait for HTTPS on the domain: the first request makes the
	// edge obtain the certificate.
	domainServingTimeout = 3 * time.Minute
)

var _ = Describe("Promote, preview and custom domain through the cell operator", Ordered,
	Label("live", "dogfood", "promote-preview-domain"), func() {
		var (
			ctx      context.Context
			cancel   context.CancelFunc
			env      Env
			core     string
			apiBase  string
			operator string
			engine   *Engine
			domain   CustomDomainSetup

			tenantID    string
			v1, v2      string
			sourceID    string
			sourceURL   string
			sourceBuild string
			source      DeliveredRelease
			targetURL   string
			promotedID  string
			target      DeliveredRelease
			attached    DeliveredRelease
			rolledBack  DeliveredRelease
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

		namespaceOf := func(environment string) string {
			return TenantNamespace(tenantID, deliveryProject, environment)
		}

		// settled waits for the EnvironmentRelease of environment to be Ready at a revision that
		// accept takes, and returns it.
		settled := func(step, environment string, accept func(DeliveredRelease) (bool, string)) DeliveredRelease {
			GinkgoHelper()
			var got DeliveredRelease
			must("", WaitFor(ctx, step, deliveredSettleTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				release, err := ReadDeliveredRelease(ctx, HostKubectl, deliveryCell, namespaceOf(environment))
				if err != nil {
					return false, err.Error()
				}
				got = release
				if !release.Settled() {
					return false, fmt.Sprintf("revision %d, observed %d, generation %d, observed %d, Ready=%v",
						release.Revision, release.ObservedRevision, release.Generation, release.ObservedGeneration, release.Ready)
				}
				return accept(release)
			}))
			return got
		}
		anyRevision := func(DeliveredRelease) (bool, string) { return true, "" }
		after := func(revision int64) func(DeliveredRelease) (bool, string) {
			return func(r DeliveredRelease) (bool, string) {
				return r.Revision > revision, fmt.Sprintf("revision %d, waiting for one above %d", r.Revision, revision)
			}
		}

		// active waits for the active release of environment to be releaseID (any release of
		// build when releaseID is empty), ACTIVE, and its URL to answer /health. It returns the
		// URL, the release and when the API was first seen reporting it.
		active := func(step, environment, releaseID, build string) (string, string, time.Time) {
			GinkgoHelper()
			var url, id string
			var seen time.Time
			must("", WaitFor(ctx, step, deliveredActiveTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				status, err := engine.Status(ctx, deliveryProject, environment)
				if err != nil {
					return false, err.Error()
				}
				release := status.ActiveRelease
				if release == nil || !strings.EqualFold(release.Status, "ACTIVE") || status.URL == "" ||
					(releaseID != "" && release.ID != releaseID) || (build != "" && release.BuildID != build) {
					return false, fmt.Sprintf("active release %+v, url %q", release, status.URL)
				}
				if seen.IsZero() {
					seen = time.Now()
				}
				code, err := CallApp(ctx, env.HTTPClient, status.URL, "/health")
				if err != nil {
					return false, err.Error()
				}
				url, id = status.URL, release.ID
				return code == http.StatusOK, fmt.Sprintf("GET %s/health: HTTP %d", status.URL, code)
			}))
			return url, id, seen
		}

		// build uploads version of the probe app, builds it for environment and returns the
		// build once it succeeded, with the source upload it built.
		build := func(step, environment, version string) (string, string) {
			GinkgoHelper()
			manifest, err := ProbeAppManifest(deliveryProject)
			must(step+": read the app's manifest", err)
			bundle, err := VersionedProbeAppBundle(deliveryProject, version)
			must(step+": bundle "+version, err)
			upload, err := engine.UploadSource(ctx, manifest, bundle)
			must(step+": upload "+version, err)
			id, err := engine.SubmitBuild(ctx, map[string]any{
				"project_id": deliveryProject, "environment": environment, "commit_sha": upload,
				"apps": []map[string]any{{
					"name": ProbeApp, "type": "server", "runtime": "node", "port": ProbePort, "start": "node server.js",
				}},
			})
			must(step+": submit the build of "+version, err)
			var ended Build
			must("", WaitFor(ctx, step+": build "+id+" ends", deliveredBuildTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				b, err := engine.GetBuild(ctx, id)
				if err != nil {
					return false, err.Error()
				}
				ended = b
				return BuildOutcome(b.Status) != "running", "build status " + b.Status
			}))
			Expect(BuildOutcome(ended.Status)).To(Equal("succeeded"), "%s: build %s: %s", step, id, ended.Error)
			return id, upload
		}

		// watch starts a watch of /version on each target.
		watch := func(targets ...string) []*RouteWatch {
			watches := make([]*RouteWatch, 0, len(targets))
			for _, t := range targets {
				watches = append(watches, WatchRoute(ctx, env.HTTPClient, t, routeWatchInterval, routeRequestTimeout))
			}
			return watches
		}

		// judge keeps the watches going through the steady window after switchedAt, stops them
		// and judges each: any transport error, any status but 200, or an answer of from to a
		// request sent after switchedAt fails. No window follows the switch.
		judge := func(step string, targets []string, watches []*RouteWatch, from, to string, switchedAt time.Time) {
			GinkgoHelper()
			if wait := time.Until(switchedAt.Add(routeSteadyWindow)); wait > 0 {
				must(step+": keep watching", Pause(ctx, wait))
			}
			var problems []error
			for i, w := range watches {
				samples := w.Stop()
				if err := JudgeRouteSwitch(samples, from, to, switchedAt); err != nil {
					problems = append(problems, fmt.Errorf("%s: %w", targets[i], err))
				} else {
					By(fmt.Sprintf("%s: %s answered %d requests, none failed", step, targets[i], len(samples)))
				}
			}
			must(step, errors.Join(problems...))
		}

		stopsAnswering := func(step, url string) {
			GinkgoHelper()
			must("", WaitFor(ctx, step, deliveredGoneTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				code, err := CallApp(ctx, env.HTTPClient, url, "/health")
				if err != nil {
					return true, ""
				}
				return code != http.StatusOK, "still HTTP 200"
			}))
		}

		BeforeAll(func() {
			ctx, cancel = context.WithTimeout(context.Background(), promotePreviewDomainBudget)
			DeferCleanup(func() { cancel() })
			env = DefaultEnv()
			Expect(HealthcheckCloud(ctx, env)).To(Succeed(), "deep health before the journey")
			Expect(KratosAdminURL()).ToNot(BeEmpty(), "set %s: the journey deletes the account it creates", KratosAdminEnv)
			core = os.Getenv(CoreContextEnv)
			Expect(core).ToNot(BeEmpty(), "set %s: the admin secret and the Tenant resource are read on core", CoreContextEnv)
			apiBase = strings.TrimRight(os.Getenv(APIInternalURLEnv), "/")
			Expect(apiBase).ToNot(BeEmpty(), "set %s: the pin goes to the API's service, never over the internet", APIInternalURLEnv)
			Expect(CellContexts()).To(ContainElement(deliveryCell), "the run has no context for %s", deliveryCell)
			Expect(os.Getenv(EdgeFleetContextEnv)).ToNot(BeEmpty(), "set %s: step 5 asks the loop-edge fleet for the domain", EdgeFleetContextEnv)
			var err error
			domain, err = DeliveryDomainFromEnv()
			must("the journey's custom domain", err)
			operator, err = AdminServiceSecret(ctx, HostKubectl, core)
			must("read the admin routes' secret", err)
			run := time.Now().UTC().Format("20060102t150405")
			v1, v2 = "v1-"+run, "v2-"+run
		})

		It("step 1: pins a new team to the operator's cell before it has a project", func() {
			email := SinkAddress("promote-"+deliveryCell, time.Now())
			password, err := NewPassword()
			must("step 1: make a password", err)
			browser, answer, err := SignUp(ctx, env, email, password)
			must("step 1: sign up", err)
			Expect(answer.Status).To(Equal(http.StatusOK), "step 1: registration answered %s", truncate(string(answer.Body), 300))
			identityID, err := browser.IdentityID(ctx, env)
			must("step 1: read the new identity", err)

			var created bool
			DeferCleanup(func() {
				// A context of its own: the journey's may be spent, and a failed run still
				// removes what it created.
				cleanup, stop := context.WithTimeout(context.Background(), 3*time.Minute)
				defer stop()
				var failures []error
				if created {
					if e := engine.DeleteProject(cleanup, deliveryProject); e != nil {
						failures = append(failures, fmt.Errorf("delete the project %s: %w", deliveryProject, e))
					}
				}
				if tenantID != "" {
					if e := engine.DeleteTenant(cleanup, tenantID); e != nil {
						failures = append(failures, fmt.Errorf("ask for the deletion of team %s: %w", tenantID, e))
					}
				}
				if e := DeleteIdentity(cleanup, env.HTTPClient, KratosAdminURL(), identityID); e != nil {
					failures = append(failures, fmt.Errorf("delete the identity %s: %w", identityID, e))
				}
				Expect(errors.Join(failures...)).To(Succeed(), "cleanup")
			})

			exchanged, err := browser.ExchangeSession(ctx, env)
			must("step 1: exchange the session", err)
			token, _ := exchanged.JSON()["access_token"].(string)
			Expect(exchanged.Status == http.StatusOK && token != "").To(BeTrue(),
				"step 1: the session of the new account was not exchanged for a token (HTTP %d)", exchanged.Status)
			engine = NewEngine(env, token)

			// The team goes to the operator's cell before it has a project, so every environment
			// it has is born there: a pin of a team with a live environment is refused.
			tenantID = claimTenant(tokenClaims(token))
			Expect(tenantID).ToNot(BeEmpty(), "step 1: the new account's token names no team")
			pinned, err := PinTenant(ctx, env.HTTPClient, apiBase, operator, tenantID, deliveryCell)
			must("step 1: pin the team before it has a project", err)
			Expect(pinned.NewCell).To(Equal(deliveryCell), "step 1: the pin of team %s", tenantID)

			team, err := engine.CreateProject(ctx, deliveryProject)
			must("step 1: create the project "+deliveryProject, err)
			created = true
			Expect(team).To(Equal(tenantID), "step 1: the project belongs to the pinned team")
			for _, environment := range []string{promoteSource, promoteTarget} {
				must("step 1: create the environment "+environment, engine.CreateEnvironment(ctx, deliveryProject, environment))
			}
			placed, err := TenantCell(ctx, HostKubectl, core, tenantID)
			must("step 1: read the Tenant resource", err)
			Expect(placed).To(Equal(deliveryCell), "step 1: the Tenant %s", tenantID)
		})

		It("step 2: deploys v1 to the source through the cell operator", func() {
			Expect(engine).ToNot(BeNil(), "step 2 needs the team of step 1")
			sourceBuild, sourceID = build("step 2", promoteSource, v1)
			sourceURL, _, _ = active("step 2: the source's release of build "+sourceBuild+" is ACTIVE and answers /health", promoteSource, "", sourceBuild)
			source = settled("step 2: the source's EnvironmentRelease is Ready on "+deliveryCell, promoteSource, anyRevision)
			Expect(source.Render.Namespaces).To(Equal([]string{namespaceOf(promoteSource)}), "step 2: the source's render")
			Expect(source.Render.Environments).To(Equal([]string{promoteSource}), "step 2: the source's render")
			Expect(source.Render.Images).To(HaveLen(1), "step 2: the source runs one image")
			Expect(source.Render.Hosts).ToNot(BeEmpty(), "step 2: the source renders a route")
		})

		It("step 3: promotes the source to the target with the target's own render", func() {
			Expect(sourceBuild).ToNot(BeEmpty(), "step 3 needs the deploy of step 2")
			var err error
			promotedID, err = engine.Promote(ctx, deliveryProject, promoteSource, promoteTarget)
			must("step 3: promote "+promoteSource+" to "+promoteTarget, err)
			targetURL, _, _ = active("step 3: the promoted release "+promotedID+" is ACTIVE on the target and answers /health",
				promoteTarget, promotedID, sourceBuild)
			Expect(targetURL).ToNot(Equal(sourceURL), "step 3: the target has a URL of its own")

			target = settled("step 3: the target's EnvironmentRelease is Ready on "+deliveryCell, promoteTarget, anyRevision)
			Expect(PromotedRenderProblems(source.Render, target.Render, namespaceOf(promoteTarget), promoteTarget)).To(BeEmpty(),
				"step 3: the target's EnvironmentRelease is not the target's render of the source's build")

			later, err := ReadDeliveredRelease(ctx, HostKubectl, deliveryCell, namespaceOf(promoteSource))
			must("step 3: read the source's EnvironmentRelease", err)
			Expect(later.Revision).To(Equal(source.Revision), "step 3: a promote out of the source changes no revision of the source")
		})

		It("step 4: opens a preview of the uploaded source and closes it", func() {
			Expect(sourceID).ToNot(BeEmpty(), "step 4 needs the upload of step 2")
			previewEnvironment := naming.PreviewEnvName(previewPullRequest)
			opened, err := engine.OpenPreview(ctx, deliveryProject, previewPullRequest, previewBranch, sourceID)
			must("step 4: open the preview", err)
			closed := false
			DeferCleanup(func() {
				if closed {
					return
				}
				cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
				defer stop()
				if err := engine.ClosePreview(cleanup, deliveryProject, opened.ID); err != nil && !IsNotFound(err) {
					GinkgoWriter.Printf("cleanup: could not close the preview %s: %v\n", opened.ID, err)
				}
			})

			var live Preview
			must("", WaitFor(ctx, "step 4: the preview "+opened.ID+" is active and answers /health", previewOpenTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				previews, err := engine.Previews(ctx, deliveryProject)
				if err != nil {
					return false, err.Error()
				}
				for _, p := range previews {
					if p.ID != opened.ID {
						continue
					}
					live = p
					if p.Status == "failed" {
						Fail("step 4: the preview " + p.ID + " ended failed")
					}
					if p.Status != "active" || p.URL == "" {
						return false, "the preview is " + p.Status
					}
					code, err := CallApp(ctx, env.HTTPClient, p.URL, "/health")
					if err != nil {
						return false, err.Error()
					}
					return code == http.StatusOK, fmt.Sprintf("GET %s/health: HTTP %d", p.URL, code)
				}
				return false, "the preview " + opened.ID + " is not listed"
			}))

			preview := settled("step 4: the preview's EnvironmentRelease is Ready on "+deliveryCell, previewEnvironment, anyRevision)
			Expect(preview.Render.Namespaces).To(Equal([]string{namespaceOf(previewEnvironment)}), "step 4: the preview's render")
			Expect(preview.Render.Environments).To(Equal([]string{previewEnvironment}), "step 4: the preview's render")
			Expect(preview.Render.Hosts).ToNot(BeEmpty(), "step 4: the preview renders a route")
			for _, host := range preview.Render.Hosts {
				Expect(source.Render.Hosts).ToNot(ContainElement(host), "step 4: the preview routes a host of the source")
			}

			must("step 4: close the preview", engine.ClosePreview(ctx, deliveryProject, opened.ID))
			closed = true
			must("", WaitFor(ctx, "step 4: the API stops listing the preview as live", deliveredGoneTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				previews, err := engine.Previews(ctx, deliveryProject)
				if err != nil {
					return false, err.Error()
				}
				for _, p := range previews {
					if p.ID == opened.ID && p.Status != "deleted" {
						return false, "the preview is " + p.Status
					}
				}
				return true, ""
			}))
			must("", WaitFor(ctx, "step 4: the preview's namespace is gone from "+deliveryCell, deliveredGoneTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				exists, err := NamespaceExists(ctx, HostKubectl, deliveryCell, namespaceOf(previewEnvironment))
				if err != nil {
					return false, err.Error()
				}
				return !exists, "the namespace " + namespaceOf(previewEnvironment) + " is still there"
			}))
			stopsAnswering("step 4: the preview's URL stops answering", live.URL)
		})

		It("step 5: adds the custom domain to the target and serves it over the same release", func() {
			Expect(target.Revision).ToNot(BeZero(), "step 5 needs the promote of step 3")
			name := domain.Domain
			workloads, err := ReadDeploymentUIDs(ctx, HostKubectl, deliveryCell, namespaceOf(promoteTarget))
			must("step 5: list the target's Deployments", err)

			if _, err := engine.GetDomain(ctx, name); err == nil {
				Fail("step 5: " + name + " is attached to this team already")
			} else if !IsNotFound(err) {
				must("step 5: read "+name, err)
			}
			created, err := engine.AddDomain(ctx, name, deliveryProject, ProbeApp, promoteTarget)
			must("step 5: add "+name+" (a refusal here can be another team holding it, such as a run before this one)", err)
			DeferCleanup(func() {
				cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
				defer stop()
				if err := engine.DeleteDomain(cleanup, name); err != nil && !IsNotFound(err) {
					GinkgoWriter.Printf("cleanup: could not remove %s: %v\n", name, err)
				}
			})
			Expect(created.Status).To(Equal("pending_verification"), "step 5: a new domain waits for DNS")
			Expect(created.Verification).ToNot(BeNil(), "step 5: the answer names the verification record")

			dns := DNSZone{BaseURL: CloudflareAPI, Client: env.HTTPClient, Zone: domain.Zone, TokenFile: domain.TokenFile}
			must("step 5: write the verification record", dns.SetTXTRecord(ctx, domain.Record, created.Verification.TXTValue))
			must("", WaitFor(ctx, "step 5: DNS answers the verification record at "+created.Verification.TXTName, domainRecordTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				found, err := TXTAnswers(ctx, created.Verification.TXTName, created.Verification.TXTValue)
				if err != nil {
					return false, err.Error()
				}
				return found, "the lookup does not answer this run's value yet"
			}))
			must("", WaitFor(ctx, "step 5: the API verifies "+name, domainVerifyTimeout, domainVerifyInterval, func(ctx context.Context) (bool, string) {
				verified, err := engine.VerifyDomain(ctx, name)
				if err != nil {
					return false, err.Error()
				}
				return verified.Status != "pending_verification", "status " + verified.Status + ": " + verified.VerificationError
			}))
			must("", WaitFor(ctx, "step 5: "+name+" becomes active", domainActivationTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				read, err := engine.GetDomain(ctx, name)
				if err != nil {
					return false, err.Error()
				}
				if read.Status == "failed" {
					Fail("step 5: " + name + " ended failed: " + read.VerificationError)
				}
				return read.Status == "active", "status " + read.Status
			}))

			attached = settled("step 5: a revision of the target with "+name+" is Ready on "+deliveryCell, promoteTarget,
				func(r DeliveredRelease) (bool, string) {
					if r.Revision <= target.Revision {
						return false, fmt.Sprintf("revision %d, the promote's was %d", r.Revision, target.Revision)
					}
					return slices.Contains(r.Render.CustomDomains, name), fmt.Sprintf("revision %d routes %v", r.Revision, r.Render.CustomDomains)
				})
			Expect(DomainRenderProblems(target.Render, attached.Render, name, true)).To(BeEmpty(),
				"step 5: the domain's revision is not the promoted release with the domain's routes")

			// The default client checks certificates against the system's authorities: a
			// certificate the edge made up for the name fails the request.
			must("", WaitFor(ctx, "step 5: GET https://"+name+"/version answers "+v1+" with a valid certificate", domainServingTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				s := askVersion(ctx, env.HTTPClient, "https://"+name+"/version", routeRequestTimeout)
				return s.Status == http.StatusOK && s.Version == v1, fmt.Sprintf("HTTP %d, version %q %s", s.Status, s.Version, s.Problem)
			}))
			fleet := os.Getenv(EdgeFleetContextEnv)
			must("", WaitFor(ctx, "step 5: the loop-edge fleet on "+fleet+" serves https://"+name+"/health", domainServingTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				code, err := RequestThroughFleet(ctx, fleet, name, "/health")
				if err != nil {
					return false, err.Error()
				}
				return code == http.StatusOK, fmt.Sprintf("HTTP %d", code)
			}))

			status, err := engine.Status(ctx, deliveryProject, promoteTarget)
			must("step 5: read the target's status", err)
			Expect(status.ActiveRelease).ToNot(BeNil(), "step 5: the target has an active release")
			Expect(status.ActiveRelease.ID).To(Equal(promotedID), "step 5: a domain keeps the promoted release active")
			kept, err := ReadDeploymentUIDs(ctx, HostKubectl, deliveryCell, namespaceOf(promoteTarget))
			must("step 5: list the target's Deployments", err)
			Expect(kept).To(Equal(workloads), "step 5: a domain reuses the target's workload")
		})

		It("step 6: a rollback keeps the custom domain and serves the rolled-back version with no failed request", func() {
			Expect(attached.Revision).ToNot(BeZero(), "step 6 needs the domain of step 5")
			targets := []string{"https://" + domain.Domain, targetURL}

			watches := watch(targets...)
			v2Build, _ := build("step 6", promoteTarget, v2)
			_, v2Release, deployedAt := active("step 6: the release of build "+v2Build+" is ACTIVE on the target", promoteTarget, "", v2Build)
			judge("step 6: deploy "+v2, targets, watches, v1, v2, deployedAt)
			deployed := settled("step 6: the target's revision of "+v2+" is Ready on "+deliveryCell, promoteTarget, after(attached.Revision))

			status, err := ReleaseStatus(ctx, env.HTTPClient, apiBase, operator, promotedID)
			must("step 6: inspect the promoted release", err)
			Expect(status).To(Equal("SUPERSEDED"), "step 6: the promoted release, the last ACTIVE before %s", v2Release)

			watches = watch(targets...)
			reactivated, err := engine.Rollback(ctx, deliveryProject, promoteTarget)
			must("step 6: roll the target back", err)
			Expect(reactivated).To(Equal(promotedID), "step 6: the rollback brings back the last release that was ACTIVE")
			_, _, rolledAt := active("step 6: the promoted release "+promotedID+" is ACTIVE again", promoteTarget, promotedID, sourceBuild)
			judge("step 6: roll back to "+v1, targets, watches, v2, v1, rolledAt)

			read, err := engine.GetDomain(ctx, domain.Domain)
			must("step 6: read "+domain.Domain, err)
			Expect(read.Status).To(Equal("active"), "step 6: the domain stays active after the rollback")
			rolledBack = settled("step 6: the target's revision of the rollback is Ready on "+deliveryCell, promoteTarget, after(deployed.Revision))
			Expect(DomainRenderProblems(attached.Render, rolledBack.Render, domain.Domain, true)).To(BeEmpty(),
				"step 6: the rollback's revision is not the promoted release with the domain's routes")
		})

		It("step 7: removes the custom domain and keeps the workload", func() {
			Expect(rolledBack.Revision).ToNot(BeZero(), "step 7 needs the rollback of step 6")
			name := domain.Domain
			workloads, err := ReadDeploymentUIDs(ctx, HostKubectl, deliveryCell, namespaceOf(promoteTarget))
			must("step 7: list the target's Deployments", err)

			must("step 7: remove "+name, engine.DeleteDomain(ctx, name))
			must("", WaitFor(ctx, "step 7: "+name+" is gone from the API", deliveredGoneTimeout, deliveredPoll, func(ctx context.Context) (bool, string) {
				read, err := engine.GetDomain(ctx, name)
				if IsNotFound(err) {
					return true, ""
				}
				if err != nil {
					return false, err.Error()
				}
				return false, "status " + read.Status
			}))
			detached := settled("step 7: a revision of the target without "+name+" is Ready on "+deliveryCell, promoteTarget,
				func(r DeliveredRelease) (bool, string) {
					if r.Revision <= rolledBack.Revision {
						return false, fmt.Sprintf("revision %d, the rollback's was %d", r.Revision, rolledBack.Revision)
					}
					return !slices.Contains(r.Render.CustomDomains, name), fmt.Sprintf("revision %d routes %v", r.Revision, r.Render.CustomDomains)
				})
			Expect(DomainRenderProblems(rolledBack.Render, detached.Render, name, false)).To(BeEmpty(),
				"step 7: the removal's revision is not the rolled-back release without the domain's routes")
			kept, err := ReadDeploymentUIDs(ctx, HostKubectl, deliveryCell, namespaceOf(promoteTarget))
			must("step 7: list the target's Deployments", err)
			Expect(kept).To(Equal(workloads), "step 7: removing a domain reuses the target's workload")
			stopsAnswering("step 7: https://"+name+" stops serving the app", "https://"+name)
		})
	})
