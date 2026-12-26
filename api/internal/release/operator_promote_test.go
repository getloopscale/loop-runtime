// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// fixedRenderInputs answers one render input whatever the release, and counts the calls.
type fixedRenderInputs struct {
	input manifests.RenderInput
	calls int
}

func (f *fixedRenderInputs) ReleaseRenderInput(context.Context, *db.Release) (manifests.RenderInput, error) {
	f.calls++
	return f.input, nil
}

type recordedHosts struct {
	env  string
	apps []ports.DeployedApp
}

func (r *recordedHosts) AuthorizeAppHosts(_ context.Context, _, _, envName string, apps []ports.DeployedApp) error {
	r.env, r.apps = envName, apps
	return nil
}

func operatorPromoteRequest() PromotionRequest {
	return PromotionRequest{TenantID: "tn-1", ProjectID: "proj-1", FromEnv: "staging", ToEnv: "production", CorrelationID: "corr-1"}
}

// A promote whose environments are not registered for delivery is not the operator's: it
// stops before any host is authorized or anything is rendered.
func TestOperatorPromoteOfUnregisteredEnvironmentsAuthorizesNothing(t *testing.T) {
	renders, hosts := &fixedRenderInputs{}, &recordedHosts{}
	p := NewOperatorPromote(OperatorPromoteDeps{Outbox: &liveEnvironments{}, Renders: renders, Hosts: hosts})
	_, err := p.Promote(context.Background(), operatorPromoteRequest(), &db.Release{ID: "rel-src", BuildID: "build-1"})
	if !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("err = %v, want ErrDeliveryEnvironmentNotFound", err)
	}
	if renders.calls != 0 || hosts.env != "" {
		t.Errorf("rendered %d times, authorized hosts of %q", renders.calls, hosts.env)
	}
}

// A promote without a source release is refused before anything is read.
func TestOperatorPromoteWithoutASourceReleaseIsRefused(t *testing.T) {
	p := NewOperatorPromote(OperatorPromoteDeps{Outbox: &liveEnvironments{err: errors.New("read")}})
	if _, err := p.Promote(context.Background(), operatorPromoteRequest(), nil); err == nil || err.Error() != "promote proj-1/staging to production: no source release" {
		t.Fatalf("err = %v, want the refusal of a promote without a source release", err)
	}
}

// The target's snapshot is rendered only from an input of the target and of its own release:
// an input that names another environment or release is refused, never recorded.
func TestOperatorPromoteRendersOnlyTheTargetsInput(t *testing.T) {
	target := &db.Release{ID: "rel-target", BuildID: "build-1", Environment: "production"}
	good := manifests.RenderInput{
		TenantID: "tn-1", ProjectID: "proj-1", Environment: "production", BuildID: "build-1", ReleaseID: "rel-target",
		BaseDomain: "apps.example.com", ClusterIssuerName: "letsencrypt", Plan: "pro", AppRequestBodyLimit: 32 << 20,
		Apps: []manifests.AppManifestInput{{Name: "web", Type: manifests.ServiceTypeServer, Port: 8080,
			ImageRef: "registry.example/web@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}},
	}
	otherEnv, otherRelease := good, good
	otherEnv.Environment = "staging"
	otherRelease.ReleaseID = "rel-src"
	for name, tc := range map[string]struct {
		input manifests.RenderInput
		ok    bool
	}{
		"the target's":    {input: good, ok: true},
		"another env":     {input: otherEnv},
		"another release": {input: otherRelease},
	} {
		t.Run(name, func(t *testing.T) {
			p := NewOperatorPromote(OperatorPromoteDeps{Renders: &fixedRenderInputs{input: tc.input}})
			snapshot, text, err := p.render(context.Background(), target)
			if !tc.ok {
				if err == nil {
					t.Fatal("rendered an input of another environment or release")
				}
				return
			}
			want, wantErr := manifests.RenderSnapshot(good)
			wantText, textErr := manifests.Render(good)
			if err != nil || wantErr != nil || textErr != nil || string(snapshot) != string(want) || text != wantText {
				t.Fatalf("render = %v; want the snapshot and manifests of the target's input (%v, %v)", err, wantErr, textErr)
			}
		})
	}
	if _, _, err := NewOperatorPromote(OperatorPromoteDeps{}).render(context.Background(), target); err == nil {
		t.Error("rendered without a renderer")
	}
}

// The hosts authorized for the target are its own render's apps, server and worker alike:
// the authorizer leaves out what has no route. Without an authorizer nothing is rendered.
func TestOperatorPromoteAuthorizesTheTargetsAppHosts(t *testing.T) {
	renders := &fixedRenderInputs{input: manifests.RenderInput{Environment: "production", Apps: []manifests.AppManifestInput{
		{Name: "web", Type: manifests.ServiceTypeServer}, {Name: "jobs", Type: manifests.ServiceTypeWorker},
	}}}
	hosts := &recordedHosts{}
	p := NewOperatorPromote(OperatorPromoteDeps{Renders: renders, Hosts: hosts})
	if err := p.authorizeHosts(context.Background(), operatorPromoteRequest(), &db.Release{Environment: "production"}); err != nil {
		t.Fatal(err)
	}
	want := []ports.DeployedApp{{Name: "web", Type: manifests.ServiceTypeServer}, {Name: "jobs", Type: manifests.ServiceTypeWorker}}
	if hosts.env != "production" || fmt.Sprint(hosts.apps) != fmt.Sprint(want) {
		t.Errorf("authorized %q %v, want production %v", hosts.env, hosts.apps, want)
	}

	unrendered := &fixedRenderInputs{}
	if err := NewOperatorPromote(OperatorPromoteDeps{Renders: unrendered}).authorizeHosts(context.Background(), operatorPromoteRequest(), &db.Release{}); err != nil || unrendered.calls != 0 {
		t.Errorf("without an authorizer: %v, rendered %d times", err, unrendered.calls)
	}
}

// The outbox's refusals of a promote answer as a deploy's do: a conflict is
// DELIVERY_OPERATION_CONFLICT and a recovering environment ENVIRONMENT_RECOVERING, with the
// cause kept for errors.Is.
func TestOperatorPromoteRefusalsCarryTheirCodes(t *testing.T) {
	for cause, code := range map[error]string{
		ports.ErrDeliveryOperationConflict:     loopruntimeerrors.ErrDeliveryOperationConflict.Code,
		ports.ErrDeliveryEnvironmentRecovering: loopruntimeerrors.ErrEnvironmentRecovering.Code,
	} {
		err := promoteRefusal(operatorPromoteRequest(), fmt.Errorf("outbox: %w", cause))
		var lre *loopruntimeerrors.LoopRuntimeError
		if !errors.As(err, &lre) || lre.Code != code || !errors.Is(err, cause) {
			t.Errorf("refusal of %v = %v, want code %s keeping the cause", cause, err, code)
		}
	}
	other := errors.New("connection reset")
	if err := promoteRefusal(operatorPromoteRequest(), other); !errors.Is(err, other) {
		t.Errorf("other error = %v, want it kept", err)
	}
	var lre *loopruntimeerrors.LoopRuntimeError
	if errors.As(promoteRefusal(operatorPromoteRequest(), other), &lre) {
		t.Errorf("an unknown error got code %s", lre.Code)
	}
}
