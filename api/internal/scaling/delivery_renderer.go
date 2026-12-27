// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/deploycontracts"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// ReleaseByID reads a release by its ID.
type ReleaseByID interface {
	GetByID(ctx context.Context, id string) (*db.Release, error)
}

// DeliveryRenderer renders the snapshot of a starting delivery operation (the decision
// worker's ports.DeliveryRenderer): the release the input names, rendered as the scaler
// renders a release in its own environment, with the changes of configuration the input
// carries. It renders the domain kind: the newest domain change carried is the environment's
// whole list of custom domains, and with none the domains come from the store, as the build
// that rendered a deploy's first snapshot read them. A change of any other kind is refused,
// and the outbox asks for none (store.PostgresDeliveryOutbox.RenderedConfigurationKinds).
type DeliveryRenderer struct {
	Scaler   *ReleaseScaler
	Releases ReleaseByID
}

// RenderedConfigurationKinds are the changes of configuration DeliveryRenderer renders.
var RenderedConfigurationKinds = map[ports.DeliveryOperationKind]bool{ports.DeliveryOperationDomain: true}

// Render renders the snapshot of in. A refusal no later attempt can lift wraps
// ports.ErrDeliveryRenderRefused, and so does every error of the render itself, which reads
// nothing; a domain of an app the release does not have is
// ports.ErrDeliveryDomainAppNotInRelease. Any other error is a read that may succeed later.
func (r *DeliveryRenderer) Render(ctx context.Context, in ports.DeliveryRenderInput) ([]byte, error) {
	what := fmt.Sprintf("delivery renderer: %s %s of environment %s", in.OperationKind, in.OperationID, in.EnvironmentUID)
	domains, err := carriedDomains(in.Configurations)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	release, err := r.Releases.GetByID(ctx, in.ReleaseID)
	if errors.Is(err, loopruntimeerrors.ErrReleaseNotFound) {
		return nil, fmt.Errorf("%s: release %s: %w: %w", what, in.ReleaseID, ports.ErrDeliveryRenderRefused, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: read release %s: %w", what, in.ReleaseID, err)
	}
	if release == nil || release.TenantID != in.TenantID {
		return nil, fmt.Errorf("%s: release %s is not a release of tenant %s: %w", what, in.ReleaseID, in.TenantID, ports.ErrDeliveryRenderRefused)
	}
	scaler := *r.Scaler
	if domains != nil {
		// The change is the whole list: nothing of the store's is rendered beside it.
		scaler.Domains = nil
	} else if scaler.Domains != nil {
		// A domain still being provisioned reaches a revision only through its own domain
		// change, asked for after its host was authorized in the registration.
		scaler.Domains = activeDomains{scaler.Domains}
	}
	input, _, err := scaler.releaseRenderInputWith(ctx, release, scaler.Configs)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if domains != nil {
		// A deploy, rollback or promote brings a release of its own, which may lack an app
		// the list routes to: the domain is left out, as the GitOps path leaves it out. A
		// domain change leaves out only a domain that is active, whose app a release after it
		// dropped; a domain it adds to an app the release lacks would never be routed, so the
		// change is refused (formal/delivery/DomainRoutes.tla).
		releaseKind := !ports.DeliveryConfigurationKinds[in.OperationKind]
		leftOut := func(app, host string) (bool, error) {
			if releaseKind {
				return true, nil
			}
			return r.active(ctx, release, app, host)
		}
		if err := routeDomains(input.Apps, domains.Domains, leftOut); err != nil {
			return nil, fmt.Errorf("%s: release %s: %w", what, release.ID, err)
		}
	}
	// The render reads nothing: what it refuses, it refuses again on the same input.
	snapshot, err := manifests.RenderSnapshot(input)
	if err != nil {
		return nil, fmt.Errorf("%s: render the snapshot of release %s: %w: %w", what, release.ID, ports.ErrDeliveryRenderRefused, err)
	}
	return snapshot, nil
}

// carriedDomains is the newest domain change of changes, which are in the order they were
// asked for, or nil when none is a domain change. A change of another kind is refused.
func carriedDomains(changes []ports.DeliveryConfigurationChange) (*ports.DomainConfiguration, error) {
	var newest *ports.DomainConfiguration
	for _, c := range changes {
		if !RenderedConfigurationKinds[c.Kind] {
			return nil, fmt.Errorf("a %s change is not rendered yet: %w", c.Kind, ports.ErrDeliveryRenderRefused)
		}
		var domains ports.DomainConfiguration
		if err := json.Unmarshal(c.Configuration, &domains); err != nil {
			return nil, fmt.Errorf("the configuration of domain change %s: %w: %w", c.OperationID, ports.ErrDeliveryRenderRefused, err)
		}
		newest = &domains
	}
	return newest, nil
}

// routeDomains gives each app the custom domains the list routes to it. A domain of an app
// the release does not have is left out when leftOut says so, and is
// ErrDeliveryDomainAppNotInRelease otherwise.
func routeDomains(apps []manifests.AppManifestInput, entries []ports.DomainEntry, leftOut func(app, host string) (bool, error)) error {
	byApp := make(map[string][]manifests.CustomDomainInput, len(apps))
	for _, e := range entries {
		byApp[e.App] = append(byApp[e.App], manifests.CustomDomainInput{
			Domain:    e.Host,
			CFManaged: e.CertificateSource == ports.DomainCertificateCloudflareEdge,
		})
	}
	for i := range apps {
		apps[i].CustomDomains = byApp[apps[i].Name]
		delete(byApp, apps[i].Name)
	}
	missing := make([]string, 0, len(byApp))
	for app := range byApp {
		missing = append(missing, app)
	}
	slices.Sort(missing)
	for _, app := range missing {
		for _, d := range byApp[app] {
			out, err := leftOut(app, d.Domain)
			if err != nil {
				return err
			}
			if !out {
				return fmt.Errorf("%w: %s routes to app %q", ports.ErrDeliveryDomainAppNotInRelease, d.Domain, app)
			}
		}
	}
	return nil
}

// active reports whether host is an active custom domain of app in release's environment.
func (r *DeliveryRenderer) active(ctx context.Context, release *db.Release, app, host string) (bool, error) {
	if r.Scaler.Domains == nil {
		return false, nil
	}
	listed, err := r.Scaler.Domains.ListActiveByApp(ctx, release.TenantID, release.ProjectID, app, release.Environment)
	if err != nil {
		return false, fmt.Errorf("read the custom domains of app %s: %w", app, err)
	}
	return slices.ContainsFunc(listed, func(d ports.CustomDomain) bool {
		return d.Domain == host && d.Status == string(statemachine.DomainActive)
	}), nil
}

// activeDomains lists the active custom domains of an app, out of what the store lists.
type activeDomains struct {
	store deploycontracts.CustomDomainQuerier
}

func (a activeDomains) ListActiveByApp(ctx context.Context, tenantID, project, app, env string) ([]ports.CustomDomain, error) {
	listed, err := a.store.ListActiveByApp(ctx, tenantID, project, app, env)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(listed, func(d ports.CustomDomain) bool {
		return d.Status != string(statemachine.DomainActive)
	}), nil
}

var _ ports.DeliveryRenderer = (*DeliveryRenderer)(nil)
