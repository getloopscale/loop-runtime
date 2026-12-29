// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package deliverydecision

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// startingStore holds one environment whose operation is starting, and records what the
// worker did with it. It decides nothing.
type startingStore struct {
	in       ports.DeliveryRenderInput
	outcome  ports.DeliveryRenderOutcome
	recorded [][]byte
	rendered bool
	failed   []string
	// recordErr is what RecordRender answers, and failOutcome what FailRender answers
	// (DeliveryRenderFailed when empty).
	recordErr   error
	failOutcome ports.DeliveryRenderOutcome
}

// FailOnProgressDeadline is never reached: the store decides no environment.
func (s *startingStore) FailOnProgressDeadline(context.Context, string, string) (ports.DeliveryDecision, error) {
	return ports.DeliveryDecision{Outcome: ports.DeliveryDecisionWithinDeadline}, nil
}

func (s *startingStore) EnvironmentsToDecide(context.Context, string, int) ([]string, error) {
	return nil, nil
}
func (s *startingStore) RequestCertification(context.Context, string) (ports.DeliveryCertificationRequest, error) {
	return ports.DeliveryCertificationRequest{}, errors.New("nothing to decide")
}
func (s *startingStore) Activate(context.Context, string, string) (ports.DeliveryDecision, error) {
	return ports.DeliveryDecision{}, errors.New("nothing to decide")
}
func (s *startingStore) EnvironmentsToRender(_ context.Context, after string, _ int) ([]string, error) {
	if after < s.in.EnvironmentUID {
		return []string{s.in.EnvironmentUID}, nil
	}
	return nil, nil
}
func (s *startingStore) RenderInput(_ context.Context, env string) (ports.DeliveryRenderInput, bool, error) {
	if len(s.failed) > 0 || s.rendered {
		return ports.DeliveryRenderInput{}, false, nil
	}
	return s.in, env == s.in.EnvironmentUID, nil
}
func (s *startingStore) RecordRender(ctx context.Context, in ports.DeliveryRenderInput, snapshot []byte) (ports.DeliveryRenderOutcome, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	s.recorded = append(s.recorded, snapshot)
	if s.recordErr != nil {
		return "", 0, s.recordErr
	}
	s.rendered = s.outcome == ports.DeliveryRenderRendered
	return s.outcome, 7, nil
}

// FailRender fails like the database: not with a context that is already done.
func (s *startingStore) FailRender(ctx context.Context, in ports.DeliveryRenderInput, reason string) (ports.DeliveryRenderOutcome, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.failOutcome != "" && s.failOutcome != ports.DeliveryRenderFailed {
		return s.failOutcome, nil
	}
	s.failed = append(s.failed, reason)
	return ports.DeliveryRenderFailed, nil
}

type renderFunc func(context.Context, ports.DeliveryRenderInput) ([]byte, error)

func (f renderFunc) Render(ctx context.Context, in ports.DeliveryRenderInput) ([]byte, error) {
	return f(ctx, in)
}

var renderStart = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

func failingRenderer(err error) renderFunc {
	return func(context.Context, ports.DeliveryRenderInput) ([]byte, error) { return nil, err }
}

func renders(snapshot string) renderFunc {
	return func(context.Context, ports.DeliveryRenderInput) ([]byte, error) { return []byte(snapshot), nil }
}

func startingInput() ports.DeliveryRenderInput {
	return ports.DeliveryRenderInput{EnvironmentUID: "env-1", OperationID: "op-1", OperationKind: ports.DeliveryOperationScale,
		ReleaseID: "rel-1", Changes: []byte(`{"scale":"op-1"}`), StartingAt: renderStart}
}

func renderPass(t *testing.T, w *Worker) Result {
	t.Helper()
	results, err := w.Pass(context.Background())
	if err != nil {
		t.Fatalf("pass: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %+v, want the starting environment's alone", results)
	}
	return results[0]
}

// A starting operation is rendered and recorded with the render input it was read with.
func TestAPassRendersTheStartingOperation(t *testing.T) {
	s := &startingStore{in: startingInput(), outcome: ports.DeliveryRenderRendered}
	w := &Worker{Store: s, Renderer: renderFunc(func(_ context.Context, in ports.DeliveryRenderInput) ([]byte, error) {
		return []byte("snapshot of " + in.ReleaseID), nil
	})}
	r := renderPass(t, w)
	if r.Render != ports.DeliveryRenderRendered || r.RenderFailed || r.Err != nil || r.Wait != nil {
		t.Fatalf("result = %+v, want rendered", r)
	}
	if len(s.recorded) != 1 || string(s.recorded[0]) != "snapshot of rel-1" || len(s.failed) != 0 {
		t.Fatalf("recorded %q, failed %q, want one render of rel-1 and no failure", s.recorded, s.failed)
	}
}

// With no renderer wired, a starting operation fails at once instead of waiting forever.
func TestAPassWithNoRendererFailsTheStartingOperation(t *testing.T) {
	s := &startingStore{in: startingInput()}
	r := renderPass(t, &Worker{Store: s})
	if !r.RenderFailed || len(s.failed) != 1 || !strings.Contains(s.failed[0], "no delivery renderer") || len(s.recorded) != 0 {
		t.Fatalf("result %+v, failed %q, recorded %d, want one failure naming the missing renderer", r, s.failed, len(s.recorded))
	}
}

// A set of changes with no release served cannot be rendered: it fails, and the renderer is
// not asked.
func TestAPassFailsAChangeWithNoReleaseServed(t *testing.T) {
	in := startingInput()
	in.ReleaseID = ""
	s := &startingStore{in: in}
	asked := 0
	r := renderPass(t, &Worker{Store: s, Renderer: renderFunc(func(context.Context, ports.DeliveryRenderInput) ([]byte, error) {
		asked++
		return []byte("x"), nil
	})})
	if !r.RenderFailed || asked != 0 || len(s.failed) != 1 || !strings.Contains(s.failed[0], "serves no release") {
		t.Fatalf("result %+v, asked %d, failed %q, want a failure without a render", r, asked, s.failed)
	}
}

// A render the renderer refuses fails at once, with the renderer's reason.
func TestAPassFailsARefusedRender(t *testing.T) {
	s := &startingStore{in: startingInput()}
	r := renderPass(t, &Worker{Store: s, Renderer: renderFunc(func(context.Context, ports.DeliveryRenderInput) ([]byte, error) {
		return nil, fmt.Errorf("min above max: %w", ports.ErrDeliveryRenderRefused)
	})})
	if !r.RenderFailed || len(s.failed) != 1 || !strings.Contains(s.failed[0], "min above max") {
		t.Fatalf("result %+v, failed %q, want a failure with the renderer's reason", r, s.failed)
	}
}

// A render failing for a reason a later pass may clear waits for that pass inside the
// render deadline, and fails once the deadline passed: retries are bounded.
func TestATransientRenderErrorWaitsUntilTheRenderDeadline(t *testing.T) {
	s := &startingStore{in: startingInput()}
	s.in.StartedFor = time.Minute
	w := &Worker{Store: s, RenderDeadline: 2 * time.Minute, Renderer: failingRenderer(errors.New("registry unavailable"))}
	if r := renderPass(t, w); r.Wait == nil || r.RenderFailed || len(s.failed) != 0 {
		t.Fatalf("inside the deadline: result %+v, failed %q, want a wait", r, s.failed)
	}
	s.in.StartedFor = 2 * time.Minute
	if r := renderPass(t, w); !r.RenderFailed || len(s.failed) != 1 || !strings.Contains(s.failed[0], "registry unavailable") {
		t.Fatalf("past the deadline: result %+v, failed %q, want a failure naming the last error", r, s.failed)
	}
}

// A render whose changes moved meanwhile is not taken as rendered: the next pass reads and
// renders again.
func TestAChangedRenderIsRenderedAgainOnTheNextPass(t *testing.T) {
	s := &startingStore{in: startingInput(), outcome: ports.DeliveryRenderChanged}
	w := &Worker{Store: s, Renderer: renderFunc(func(context.Context, ports.DeliveryRenderInput) ([]byte, error) {
		return []byte("x"), nil
	})}
	if r := renderPass(t, w); r.Render != ports.DeliveryRenderChanged {
		t.Fatalf("result %+v, want changed", r)
	}
	s.outcome = ports.DeliveryRenderRendered
	if r := renderPass(t, w); r.Render != ports.DeliveryRenderRendered || len(s.recorded) != 2 {
		t.Fatalf("result %+v after %d renders, want rendered on the second", r, len(s.recorded))
	}
}

// A renderer that hangs until its call times out still lets the pass fail the operation past
// the deadline: the failure has a context of its own.
func TestAHangingRendererStillFailsTheOperationPastTheDeadline(t *testing.T) {
	s := &startingStore{in: startingInput()}
	s.in.StartedFor = 3 * time.Minute
	w := &Worker{Store: s, CallTimeout: 20 * time.Millisecond, Renderer: renderFunc(func(ctx context.Context, _ ports.DeliveryRenderInput) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})}
	if r := renderPass(t, w); !r.RenderFailed || r.Err != nil || len(s.failed) != 1 || !strings.Contains(s.failed[0], "deadline exceeded") {
		t.Fatalf("result %+v, failed %q, want the operation failed naming the timeout", r, s.failed)
	}
}

// A snapshot the database refuses for good fails the operation at once instead of being
// recorded again on every pass.
func TestARefusedRecordFailsTheOperation(t *testing.T) {
	s := &startingStore{in: startingInput(), recordErr: fmt.Errorf("more than 64 components: %w", ports.ErrDeliveryInvalidRequest)}
	r := renderPass(t, &Worker{Store: s, Renderer: renders("x")})
	if !r.RenderFailed || r.Err != nil || len(s.failed) != 1 || !strings.Contains(s.failed[0], "64 components") {
		t.Fatalf("result %+v, failed %q, want the operation failed with the refusal", r, s.failed)
	}
}

// A record failing for a reason a later pass may clear is retried inside the deadline and
// fails the operation past it.
func TestARecordThatKeepsFailingEndsAtTheDeadline(t *testing.T) {
	s := &startingStore{in: startingInput(), recordErr: errors.New("connection reset")}
	s.in.StartedFor = time.Minute
	w := &Worker{Store: s, RenderDeadline: 2 * time.Minute, Renderer: renders("x")}
	if r := renderPass(t, w); r.Err == nil || r.RenderFailed || len(s.failed) != 0 {
		t.Fatalf("inside the deadline: result %+v, failed %q, want the error and no failure", r, s.failed)
	}
	s.in.StartedFor = 2 * time.Minute
	if r := renderPass(t, w); !r.RenderFailed || len(s.failed) != 1 || !strings.Contains(s.failed[0], "connection reset") {
		t.Fatalf("past the deadline: result %+v, failed %q, want a failure naming the last error", r, s.failed)
	}
}

// A failure whose changes moved since they were read is not recorded: the pass reports the
// change, and the next one renders again.
func TestAFailureWhoseChangesMovedIsNotRecorded(t *testing.T) {
	s := &startingStore{in: startingInput(), failOutcome: ports.DeliveryRenderChanged}
	r := renderPass(t, &Worker{Store: s, Renderer: failingRenderer(fmt.Errorf("bad value: %w", ports.ErrDeliveryRenderRefused))})
	if r.RenderFailed || r.Render != ports.DeliveryRenderChanged || len(s.failed) != 0 {
		t.Fatalf("result %+v, failed %q, want changed and no failure", r, s.failed)
	}
}
