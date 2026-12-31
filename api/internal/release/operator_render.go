// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
)

// The render of a starting operation of an environment registered for delivery (§929 of the
// operator plan). The decision worker reads what the operation renders and hands it here: the
// release to render, which is the operation's own or the one the environment serves, and the
// changes of configuration it carries, in the order they were asked for. The render is the
// release's render input in its environment now (the saved scaling and the active domains,
// as a rollback renders, #625), paused when the environment's last pause or resume that
// succeeded was a pause, with each change applied on top in order. The snapshot always holds
// the canonical ScaledObject, so a scale, a pause and a resume change only objects the
// confirmed revision already has.

// OperatorRenderReleases reads the release a starting operation renders.
type OperatorRenderReleases interface {
	GetByIDForTenant(ctx context.Context, tenantID, releaseID string) (*db.Release, error)
}

// DeliveryPauseStates reads where an environment's pause stands
// (store.PostgresDeliveryOutbox.PauseState).
type DeliveryPauseStates interface {
	PauseState(ctx context.Context, q db.DBTX, tenantID, environmentUID, operationID string) (ports.DeliveryPauseState, error)
}

// OperatorRender is the ports.DeliveryRenderer of the decision worker. Every field is
// required, and all of them read on the worker pool: the worker renders for every tenant.
type OperatorRender struct {
	Releases OperatorRenderReleases
	Inputs   ReleaseRenderInputs
	Pause    DeliveryPauseStates
	// Reader is the pool the pause state is read on.
	Reader db.DBTX

	// snapshot renders the input; nil is manifests.RenderSnapshot. Tests read the input here.
	snapshot func(manifests.RenderInput) ([]byte, error)
}

var _ ports.DeliveryRenderer = (*OperatorRender)(nil)

// errOperatorRenderNotWired is returned by a render with a dependency missing. It is not a
// refusal: the worker retries it until its render deadline, and the operation fails then.
var errOperatorRenderNotWired = errors.New("operator render: a release reader, a render input, a pause state and a reader are required")

// Render renders the snapshot of the starting operation in. A release that does not exist,
// a change of configuration that does not apply to the release, and a render the manifests
// refuse are final (ports.ErrDeliveryRenderRefused); a failure to read is retried.
func (r *OperatorRender) Render(ctx context.Context, in ports.DeliveryRenderInput) ([]byte, error) {
	if r.Releases == nil || r.Inputs == nil || r.Pause == nil || r.Reader == nil {
		return nil, errOperatorRenderNotWired
	}
	rel, err := r.Releases.GetByIDForTenant(ctx, in.TenantID, in.ReleaseID)
	if err != nil {
		return nil, fmt.Errorf("operator render: read release %s: %w", in.ReleaseID, err)
	}
	if rel == nil {
		return nil, fmt.Errorf("operator render: release %s of operation %s does not exist: %w", in.ReleaseID, in.OperationID, ports.ErrDeliveryRenderRefused)
	}
	input, err := r.Inputs.ReleaseRenderInput(ctx, rel)
	if err != nil {
		return nil, fmt.Errorf("operator render: render input of release %s: %w", rel.ID, err)
	}
	pause, err := r.Pause.PauseState(ctx, r.Reader, in.TenantID, in.EnvironmentUID, in.OperationID)
	if err != nil {
		return nil, fmt.Errorf("operator render: pause state of environment %s: %w", in.EnvironmentUID, err)
	}
	input.Paused = pause.Effective
	for _, change := range in.Configurations {
		if input, err = applyConfigurationChange(input, change); err != nil {
			return nil, fmt.Errorf("operator render: operation %s: %w", in.OperationID, err)
		}
	}
	render := r.snapshot
	if render == nil {
		render = manifests.RenderSnapshot
	}
	snapshot, err := render(input)
	if err != nil {
		return nil, fmt.Errorf("operator render: snapshot of release %s: %v: %w", rel.ID, err, ports.ErrDeliveryRenderRefused)
	}
	return snapshot, nil
}

// applyConfigurationChange applies one carried change of configuration to input. Apps is
// copied before a change of scale writes to it: the input may share its slice with the
// render input's source.
func applyConfigurationChange(input manifests.RenderInput, change ports.DeliveryConfigurationChange) (manifests.RenderInput, error) {
	switch change.Kind {
	case ports.DeliveryOperationScale:
		var c ports.ScaleConfiguration
		if err := decodeConfiguration(change, &c); err != nil {
			return input, err
		}
		apps := append([]manifests.AppManifestInput(nil), input.Apps...)
		for i := range apps {
			if apps[i].Name == c.App {
				apps[i] = scaling.ScaledManifestApp(apps[i], c)
				input.Apps = apps
				return input, nil
			}
		}
		return input, fmt.Errorf("scale %s names app %q, which the release does not have: %w", change.OperationID, c.App, ports.ErrDeliveryRenderRefused)
	case ports.DeliveryOperationPause, ports.DeliveryOperationResume:
		var c ports.PauseConfiguration
		if err := decodeConfiguration(change, &c); err != nil {
			return input, err
		}
		if c.Paused != (change.Kind == ports.DeliveryOperationPause) {
			return input, fmt.Errorf("%s %s carries paused=%t: %w", change.Kind, change.OperationID, c.Paused, ports.ErrDeliveryRenderRefused)
		}
		input.Paused = c.Paused
		return input, nil
	}
	// A domain change has no producer yet: the custom domains an operator snapshot holds are
	// the active ones the render input reads.
	return input, fmt.Errorf("a %s change (%s) is not rendered for an operator cell: %w", change.Kind, change.OperationID, ports.ErrDeliveryRenderRefused)
}

// decodeConfiguration decodes a carried configuration, refusing a field it does not know:
// the request checked it, so an unknown field is a change the render would drop.
func decodeConfiguration(change ports.DeliveryConfigurationChange, into any) error {
	dec := json.NewDecoder(bytes.NewReader(change.Configuration))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("the configuration of %s %s: %v: %w", change.Kind, change.OperationID, err, ports.ErrDeliveryRenderRefused)
	}
	return nil
}
