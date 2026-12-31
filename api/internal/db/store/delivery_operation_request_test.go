// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

func requestOf(kind ports.DeliveryOperationKind) ports.DeliveryOperationRequest {
	in := ports.DeliveryOperationRequest{DeliveryRevisionRequest: ports.DeliveryRevisionRequest{
		TenantID: "tenant-a", EnvironmentUID: "0f8fad5b-d9cb-469f-a165-70867728950e",
		OperationID: "7c9e6679-7425-40de-944b-e07fc1f90ae7", OperationKind: kind,
		RequestDigest: strings.Repeat("a", 64),
	}}
	switch {
	case kind == ports.DeliveryOperationDomain:
		in.Configuration = []byte(`{"domains":[{"app":"web","host":"shop.example.com","certificate_source":"cert_manager"}]}`)
	case kind == ports.DeliveryOperationScale:
		in.Configuration = []byte(`{"app":"web","replicas":2}`)
	case kind == ports.DeliveryOperationResume:
		in.Configuration = []byte(`{"paused":false}`)
	case ports.DeliveryConfigurationKinds[kind]:
		in.Configuration = []byte(`{"paused":true}`)
	default:
		in.ReleaseID, in.Snapshot = "rel-1", []byte("snapshot")
	}
	return in
}

// Nothing asks the decision worker for a render before a renderer is wired: a change of
// configuration, or a deploy with no snapshot, is refused until then, and a deploy with its
// snapshot is not.
func TestARequestThatNeedsARenderIsRefusedUntilARendererIsWired(t *testing.T) {
	noSnapshot := requestOf(ports.DeliveryOperationDeploy)
	noSnapshot.Snapshot = nil
	cases := []struct {
		name string
		in   ports.DeliveryOperationRequest
	}{
		{"scale", requestOf(ports.DeliveryOperationScale)},
		{"pause", requestOf(ports.DeliveryOperationPause)},
		{"resume", requestOf(ports.DeliveryOperationResume)},
		{"domain", requestOf(ports.DeliveryOperationDomain)},
		{"deploy with no snapshot", noSnapshot},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			unwired := &PostgresDeliveryOutbox{}
			if _, _, _, err := unwired.validateRequest("request", c.in); !errors.Is(err, ports.ErrDeliveryRenderNotWired) {
				t.Fatalf("without a renderer: %v, want ErrDeliveryRenderNotWired", err)
			}
			wired := &PostgresDeliveryOutbox{RendersStartingOperations: true}
			if _, _, _, err := wired.validateRequest("request", c.in); err != nil {
				t.Fatalf("with a renderer: %v, want the request accepted", err)
			}
		})
	}
	if _, _, _, err := (&PostgresDeliveryOutbox{}).validateRequest("request", requestOf(ports.DeliveryOperationDeploy)); err != nil {
		t.Fatalf("a deploy with its snapshot and no renderer: %v, want it accepted", err)
	}
}

// A change of configuration carries its configuration alone, a JSON object; a deploy carries
// none.
func TestARequestCarriesWhatItsKindCarries(t *testing.T) {
	wired := &PostgresDeliveryOutbox{RendersStartingOperations: true}
	withRelease := requestOf(ports.DeliveryOperationScale)
	withRelease.ReleaseID = "rel-1"
	notObject := requestOf(ports.DeliveryOperationDomain)
	notObject.Configuration = []byte(`["a"]`)
	empty := requestOf(ports.DeliveryOperationDomain)
	empty.Configuration = []byte(`{}`)
	unordered := requestOf(ports.DeliveryOperationScale)
	unordered.Configuration = []byte(`{"replicas":2,"app":"web"}`)
	pauseAsResume := requestOf(ports.DeliveryOperationResume)
	pauseAsResume.Configuration = []byte(`{"paused":true}`)
	configuredDeploy := requestOf(ports.DeliveryOperationDeploy)
	configuredDeploy.Configuration = []byte(`{"paused":true}`)
	for name, in := range map[string]ports.DeliveryOperationRequest{
		"scale with a release": withRelease, "domain not an object": notObject, "domain empty": empty,
		"deploy with a configuration": configuredDeploy, "scale not canonical": unordered,
		"resume that pauses": pauseAsResume,
	} {
		if _, _, _, err := wired.validateRequest("request", in); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
			t.Errorf("%s: %v, want ErrDeliveryInvalidRequest", name, err)
		}
	}
}

// A domain request carries the canonical list: one that is out of order is refused, not
// reordered, so the caller's digest is the digest of what is recorded.
func TestADomainRequestCarriesTheCanonicalList(t *testing.T) {
	wired := &PostgresDeliveryOutbox{RendersStartingOperations: true}
	in := requestOf(ports.DeliveryOperationDomain)
	in.Configuration = []byte(`{"domains":[{"app":"web","host":"b.example.com","certificate_source":"cert_manager"},{"app":"web","host":"a.example.com","certificate_source":"cert_manager"}]}`)
	if _, _, _, err := wired.validateRequest("request", in); !errors.Is(err, ports.ErrDeliveryDomainConfigurationNotCanonical) {
		t.Fatalf("an unsorted list: %v, want ErrDeliveryDomainConfigurationNotCanonical", err)
	}
	canonical, err := ports.CanonicalDomainConfiguration(in.Configuration)
	if err != nil {
		t.Fatal(err)
	}
	in.Configuration = canonical
	if _, _, _, err := wired.validateRequest("request", in); err != nil {
		t.Fatalf("the canonical list: %v, want it accepted", err)
	}
}

// The removal of the last app carries the empty snapshot it was rendered with at request
// time, with or without a renderer: nothing renders it later. One with no snapshot, or none
// of the release it was rendered from, is refused before the database.
func TestARemovalCarriesItsSnapshotAndRelease(t *testing.T) {
	for _, o := range []*PostgresDeliveryOutbox{{}, {RendersStartingOperations: true}} {
		if _, _, _, err := o.validateRequest("request", requestOf(ports.DeliveryOperationRemoveApp)); err != nil {
			t.Fatalf("a removal with its snapshot and release (renderer %v): %v, want it accepted", o.RendersStartingOperations, err)
		}
		noSnapshot := requestOf(ports.DeliveryOperationRemoveApp)
		noSnapshot.Snapshot = nil
		noRelease := requestOf(ports.DeliveryOperationRemoveApp)
		noRelease.ReleaseID = ""
		for name, in := range map[string]ports.DeliveryOperationRequest{"no snapshot": noSnapshot, "no release": noRelease} {
			if _, _, _, err := o.validateRequest("request", in); !errors.Is(err, ports.ErrDeliveryInvalidRequest) {
				t.Errorf("a removal with %s (renderer %v): %v, want ErrDeliveryInvalidRequest", name, o.RendersStartingOperations, err)
			}
		}
	}
}
