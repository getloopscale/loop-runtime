// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

type renderReleases struct {
	release *db.Release
	err     error
}

func (r renderReleases) GetByIDForTenant(_ context.Context, _, releaseID string) (*db.Release, error) {
	if r.err != nil || r.release == nil || r.release.ID != releaseID {
		return nil, r.err
	}
	return r.release, nil
}

type renderInputs struct{ input manifests.RenderInput }

func (r renderInputs) ReleaseRenderInput(context.Context, *db.Release) (manifests.RenderInput, error) {
	return r.input, nil
}

type pauseStates struct {
	state ports.DeliveryPauseState
	err   error
}

func (p pauseStates) PauseState(context.Context, db.DBTX, string, string, string) (ports.DeliveryPauseState, error) {
	return p.state, p.err
}

const renderReleaseID = "rel-1"

func renderBase() manifests.RenderInput {
	return manifests.RenderInput{
		TenantID: "tn-1", ProjectID: "shop", Environment: "production", BuildID: "bld-1", ReleaseID: renderReleaseID,
		BaseDomain: "apps.example.com", ClusterIssuerName: "letsencrypt", Plan: "pro", AppRequestBodyLimit: 32 << 20,
		Apps: []manifests.AppManifestInput{
			{Name: "web", Type: manifests.ServiceTypeServer, Port: 8080, Replicas: 1,
				ImageRef: "registry.example/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			{Name: "jobs", Type: manifests.ServiceTypeWorker, Replicas: 1,
				ImageRef: "registry.example/jobs@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		},
	}
}

// newRender is the operator's render over fakes, recording the input it renders.
func newRender(state ports.DeliveryPauseState, rendered *manifests.RenderInput) *OperatorRender {
	return &OperatorRender{
		Releases: renderReleases{release: &db.Release{ID: renderReleaseID}},
		Inputs:   renderInputs{input: renderBase()},
		Pause:    pauseStates{state: state},
		Reader:   &db.PgxAdapter{},
		snapshot: func(in manifests.RenderInput) ([]byte, error) {
			*rendered = in
			return manifests.RenderSnapshot(in)
		},
	}
}

func scaleChange(t *testing.T, id string, c ports.ScaleConfiguration) ports.DeliveryConfigurationChange {
	t.Helper()
	raw, err := ports.CanonicalScaleConfiguration(c)
	if err != nil {
		t.Fatal(err)
	}
	return ports.DeliveryConfigurationChange{Kind: ports.DeliveryOperationScale, OperationID: id, Configuration: raw}
}

func pauseChange(t *testing.T, id string, kind ports.DeliveryOperationKind) ports.DeliveryConfigurationChange {
	t.Helper()
	raw, err := ports.CanonicalPauseConfiguration(kind)
	if err != nil {
		t.Fatal(err)
	}
	return ports.DeliveryConfigurationChange{Kind: kind, OperationID: id, Configuration: raw}
}

func renderIn(changes ...ports.DeliveryConfigurationChange) ports.DeliveryRenderInput {
	return ports.DeliveryRenderInput{
		TenantID: "tn-1", EnvironmentUID: "0b6c1f7e-1d2a-4c3b-9e8f-7a6b5c4d3e2f", OperationID: "1c7d2e8f-2e3b-4d4c-8f9a-8b7c6d5e4f3a",
		OperationKind: ports.DeliveryOperationScale, ReleaseID: renderReleaseID, Configurations: changes,
	}
}

func intp(v int) *int { return &v }

// The carried changes apply in the order they were asked for, the later scale of an app over
// the earlier, on the release's render input, and the snapshot is the render of the result.
func TestOperatorRenderAppliesTheCarriedChangesInOrder(t *testing.T) {
	var rendered manifests.RenderInput
	r := newRender(ports.DeliveryPauseState{}, &rendered)

	got, err := r.Render(context.Background(), renderIn(
		scaleChange(t, "s1", ports.ScaleConfiguration{App: "web", Replicas: intp(3)}),
		pauseChange(t, "p1", ports.DeliveryOperationPause),
		scaleChange(t, "s2", ports.ScaleConfiguration{App: "web", MinReplicas: intp(2), MaxReplicas: intp(4), TargetCPUPct: intp(70)}),
	))
	if err != nil {
		t.Fatalf("render: %v", err)
	}

	web, jobs := rendered.Apps[0], rendered.Apps[1]
	if !rendered.Paused || web.Autoscaling == nil || web.Autoscaling.MinReplicas != 2 || web.Autoscaling.MaxReplicas != 4 ||
		web.Autoscaling.TargetCPU != 70 || web.Replicas != 0 || jobs.Replicas != 1 || jobs.Autoscaling != nil {
		t.Fatalf("rendered paused=%t web=%+v (%+v) jobs=%+v, want paused, web at 2..4 on 70%% CPU, jobs as released",
			rendered.Paused, web, web.Autoscaling, jobs)
	}
	want, err := manifests.RenderSnapshot(rendered)
	if err != nil || string(got) != string(want) {
		t.Fatalf("snapshot is not the render of the input (%v)", err)
	}
	if base := r.Inputs.(renderInputs).input; base.Apps[0].Replicas != 1 || base.Apps[0].Autoscaling != nil {
		t.Fatal("the render wrote to the render input's apps")
	}
}

// A fixed count renders as fixed replicas, as a deploy renders the same scale saved.
func TestOperatorRenderScalesAnAppToAFixedCount(t *testing.T) {
	var rendered manifests.RenderInput
	if _, err := newRender(ports.DeliveryPauseState{}, &rendered).Render(context.Background(),
		renderIn(scaleChange(t, "s1", ports.ScaleConfiguration{App: "web", Replicas: intp(3)}))); err != nil {
		t.Fatalf("render: %v", err)
	}
	if web := rendered.Apps[0]; web.Replicas != 3 || web.Autoscaling != nil || rendered.Paused {
		t.Fatalf("web = %+v paused=%t, want 3 fixed replicas, not paused", web, rendered.Paused)
	}
}

// The render starts from the environment's effective pause: a scale of a paused environment
// stays paused, and a resume it carries resumes it.
func TestOperatorRenderStartsFromTheEffectivePause(t *testing.T) {
	paused := ports.DeliveryPauseState{Effective: true}
	for _, tc := range []struct {
		name    string
		state   ports.DeliveryPauseState
		changes []ports.DeliveryConfigurationChange
		want    bool
	}{
		{"a scale of a paused environment", paused, []ports.DeliveryConfigurationChange{
			scaleChange(t, "s1", ports.ScaleConfiguration{App: "web", Replicas: intp(2)})}, true},
		{"a resume of a paused environment", paused, []ports.DeliveryConfigurationChange{
			pauseChange(t, "r1", ports.DeliveryOperationResume)}, false},
		{"a pause asked for and not yet effective", ports.DeliveryPauseState{Requested: true}, []ports.DeliveryConfigurationChange{
			scaleChange(t, "s1", ports.ScaleConfiguration{App: "web", Replicas: intp(2)})}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rendered manifests.RenderInput
			if _, err := newRender(tc.state, &rendered).Render(context.Background(), renderIn(tc.changes...)); err != nil {
				t.Fatalf("render: %v", err)
			}
			if rendered.Paused != tc.want {
				t.Fatalf("paused = %t, want %t", rendered.Paused, tc.want)
			}
		})
	}
}

// What no later attempt can render is refused, so the operation fails with
// MANIFEST_RENDER_FAILED; a failure to read is retried.
func TestOperatorRenderRefusesOnlyWhatNoRetryCanRender(t *testing.T) {
	readFailed := errors.New("connection reset")
	refused := []struct {
		name   string
		render func(*OperatorRender)
		in     ports.DeliveryRenderInput
	}{
		{"a scale of an app the release does not have", nil,
			renderIn(scaleChange(t, "s1", ports.ScaleConfiguration{App: "api", Replicas: intp(2)}))},
		{"a domain change", nil, renderIn(ports.DeliveryConfigurationChange{Kind: ports.DeliveryOperationDomain, OperationID: "d1",
			Configuration: json.RawMessage(`{"domains":[]}`)})},
		{"a pause whose configuration says resume", nil, renderIn(ports.DeliveryConfigurationChange{Kind: ports.DeliveryOperationPause,
			OperationID: "p1", Configuration: json.RawMessage(`{"paused":false}`)})},
		{"a configuration with an unknown field", nil, renderIn(ports.DeliveryConfigurationChange{Kind: ports.DeliveryOperationScale,
			OperationID: "s1", Configuration: json.RawMessage(`{"app":"web","replicas":2,"bogus":1}`)})},
		{"a release that does not exist", func(r *OperatorRender) { r.Releases = renderReleases{} }, renderIn()},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			var rendered manifests.RenderInput
			r := newRender(ports.DeliveryPauseState{}, &rendered)
			if tc.render != nil {
				tc.render(r)
			}
			if _, err := r.Render(context.Background(), tc.in); !errors.Is(err, ports.ErrDeliveryRenderRefused) {
				t.Fatalf("render = %v, want ErrDeliveryRenderRefused", err)
			}
		})
	}
	retried := []struct {
		name   string
		render func(*OperatorRender)
	}{
		{"the release cannot be read", func(r *OperatorRender) { r.Releases = renderReleases{err: readFailed} }},
		{"the pause cannot be read", func(r *OperatorRender) { r.Pause = pauseStates{err: readFailed} }},
		{"nothing is wired", func(r *OperatorRender) { r.Pause = nil }},
	}
	for _, tc := range retried {
		t.Run(tc.name, func(t *testing.T) {
			var rendered manifests.RenderInput
			r := newRender(ports.DeliveryPauseState{}, &rendered)
			tc.render(r)
			_, err := r.Render(context.Background(), renderIn())
			if err == nil || errors.Is(err, ports.ErrDeliveryRenderRefused) {
				t.Fatalf("render = %v, want an error the worker retries", err)
			}
		})
	}
}
