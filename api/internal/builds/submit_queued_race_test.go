// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package builds_test

import (
	"context"
	"errors"
	"testing"

	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// onlyBuild returns the one build the submission created.
func (f *orchestratorFakes) onlyBuild(t *testing.T) (string, string, string) {
	t.Helper()
	if len(f.buildStore.builds) != 1 {
		t.Fatalf("builds = %d, want 1", len(f.buildStore.builds))
	}
	for id, b := range f.buildStore.builds {
		return id, b.Status, b.ErrorMessage
	}
	return "", "", ""
}

func (f *orchestratorFakes) eventsOfType(eventType string) int {
	n := 0
	for _, e := range f.eventStore.events {
		if e.EventType == eventType {
			n++
		}
	}
	return n
}

// stopTheQueuedBuild does what the reaper or a cancellation does to the one
// QUEUED build: it moves it to a terminal state with its own reason.
func (f *orchestratorFakes) stopTheQueuedBuild(status, reason string) {
	for _, b := range f.buildStore.builds {
		b.Status, b.ErrorMessage = status, reason
	}
}

// The build waits QUEUED while its source resolves again; the reaper or a
// cancellation may end it in that time. The submission then starts no
// workflow and emits nothing for a build it no longer owns.
func TestASubmissionWhoseQueuedBuildWasStoppedStartsNoWorkflow(t *testing.T) {
	for _, stopped := range []string{"FAILED", "CANCELLED"} {
		t.Run(stopped, func(t *testing.T) {
			fakes := newOrchestratorFakes()
			fakes.sources.onLookup = func(n int) {
				if n == 2 {
					fakes.stopTheQueuedBuild(stopped, "stopped by another actor")
				}
			}

			_, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), defaultSubmitReq())
			if !errors.Is(err, loopruntimeerrors.ErrBuildAlreadyCompleted) {
				t.Fatalf("SubmitBuild = %v, want ErrBuildAlreadyCompleted", err)
			}
			if len(fakes.workflow.submitted) != 0 {
				t.Fatalf("a workflow started for a build already %s", stopped)
			}
			_, status, reason := fakes.onlyBuild(t)
			if status != stopped || reason != "stopped by another actor" {
				t.Fatalf("build = %s (%q), want it left %s with the other actor's reason", status, reason, stopped)
			}
			if n := fakes.eventsOfType("build.started") + fakes.eventsOfType("build.failed"); n != 0 {
				t.Fatalf("the submission emitted %d events for a build it no longer owns", n)
			}
		})
	}
}

// The source is collected while the reaper already failed the build: the
// submission's own failure loses the transition and leaves the reaper's
// reason and event alone.
func TestAFailedSubmissionDoesNotOverwriteABuildAnotherActorEnded(t *testing.T) {
	fakes := newOrchestratorFakes()
	fakes.sources.collectAfter = 1
	// The reaper acts before the second resolution answers.
	fakes.sources.beforeLookup = func(n int) {
		if n == 2 {
			fakes.stopTheQueuedBuild("FAILED", "reaped")
		}
	}

	_, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), defaultSubmitReq())
	if !errors.Is(err, loopruntimeerrors.ErrSourceNotFound) {
		t.Fatalf("SubmitBuild = %v, want ErrSourceNotFound", err)
	}
	_, status, reason := fakes.onlyBuild(t)
	if status != "FAILED" || reason != "reaped" {
		t.Fatalf("build = %s (%q), want FAILED with the reaper's reason", status, reason)
	}
	if n := fakes.eventsOfType("build.failed"); n != 0 {
		t.Fatalf("the submission emitted build.failed %d times for a build it did not fail", n)
	}
}

// The workflow started, and before the build moves to RUNNING a cancellation
// ends it: build.started is not emitted for a build that never ran.
func TestBuildStartedIsEmittedOnlyWhenTheBuildMovesToRunning(t *testing.T) {
	fakes := newOrchestratorFakes()
	fakes.workflow.onSubmit = func() { fakes.stopTheQueuedBuild("CANCELLED", "cancelled") }

	if _, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), defaultSubmitReq()); err != nil {
		t.Fatalf("SubmitBuild: %v", err)
	}
	if n := fakes.eventsOfType("build.started"); n != 0 {
		t.Fatalf("build.started emitted %d times for a build cancelled before it ran", n)
	}
}

// The request ends while the second resolution waits; the build it created
// is still failed, on a context of its own.
func TestASubmissionCancelledDuringItsSecondResolutionStillFailsItsBuild(t *testing.T) {
	fakes := newOrchestratorFakes()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fakes.buildStore.failOnDoneContext = true
	fakes.sources.onLookup = func(n int) {
		if n == 1 {
			cancel()
		}
	}
	fakes.sources.collectAfter = 1

	_, err := fakes.buildOrchestrator().SubmitBuild(ctx, defaultSubmitReq())
	if err == nil {
		t.Fatal("SubmitBuild succeeded with its source collected")
	}
	if _, status, _ := fakes.onlyBuild(t); status != "FAILED" {
		t.Fatalf("build = %s, want FAILED even though the request ended", status)
	}
}

// The second resolution succeeded and the request ends before the build is
// read back: the read fails, and the build it created is failed anyway, on a
// context of its own, instead of holding the environment until the reaper.
func TestASubmissionWhoseQueuedReadFailsStillFailsItsBuild(t *testing.T) {
	fakes := newOrchestratorFakes()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fakes.buildStore.failOnDoneContext = true
	fakes.sources.onLookup = func(n int) {
		if n == 2 {
			cancel()
		}
	}

	_, err := fakes.buildOrchestrator().SubmitBuild(ctx, defaultSubmitReq())
	if err == nil {
		t.Fatal("SubmitBuild succeeded without reading its build back")
	}
	if len(fakes.workflow.submitted) != 0 {
		t.Fatal("a workflow started for a build the submission could not read")
	}
	if _, status, _ := fakes.onlyBuild(t); status != "FAILED" {
		t.Fatalf("build = %s, want FAILED", status)
	}
	if n := fakes.eventsOfType("build.failed"); n != 1 {
		t.Fatalf("build.failed emitted %d times, want 1", n)
	}
}

// The reaper ended the build and the read back then fails: the submission's
// failure loses the transition, and the reaper's reason stands.
func TestAFailedQueuedReadKeepsTheOutcomeOfTheActorThatEndedTheBuild(t *testing.T) {
	fakes := newOrchestratorFakes()
	fakes.sources.onLookup = func(n int) {
		if n == 2 {
			fakes.stopTheQueuedBuild("FAILED", "reaped")
			fakes.buildStore.readForTenantErr = errors.New("connection reset")
		}
	}

	if _, err := fakes.buildOrchestrator().SubmitBuild(context.Background(), defaultSubmitReq()); err == nil {
		t.Fatal("SubmitBuild succeeded without reading its build back")
	}
	if _, status, reason := fakes.onlyBuild(t); status != "FAILED" || reason != "reaped" {
		t.Fatalf("build = %s (%q), want FAILED with the reaper's reason", status, reason)
	}
	if n := fakes.eventsOfType("build.failed"); n != 0 {
		t.Fatalf("the submission emitted build.failed %d times for a build it did not fail", n)
	}
}

// The request ends after the build was read back QUEUED and before its
// workflow is created: the creation fails with the request's context, and
// the build is failed on a context of its own instead of waiting QUEUED for
// the reaper.
func TestASubmissionCancelledBetweenTheGuardAndTheWorkflowFailsItsBuild(t *testing.T) {
	fakes := newOrchestratorFakes()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fakes.buildStore.failOnDoneContext = true
	fakes.workflow.onSubmit = func() {
		cancel()
		fakes.workflow.err = ctx.Err()
	}

	if _, err := fakes.buildOrchestrator().SubmitBuild(ctx, defaultSubmitReq()); !errors.Is(err, context.Canceled) {
		t.Fatalf("SubmitBuild = %v, want the cancellation", err)
	}
	if len(fakes.workflow.submitted) != 0 {
		t.Fatal("a workflow was recorded for a cancelled submission")
	}
	if _, status, _ := fakes.onlyBuild(t); status != "FAILED" {
		t.Fatalf("build = %s, want FAILED", status)
	}
	if n := fakes.eventsOfType("build.failed"); n != 1 {
		t.Fatalf("build.failed emitted %d times, want 1", n)
	}
}
