// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// The configurations of a scale (DeliveryOperationScale), a pause (DeliveryOperationPause)
// and a resume (DeliveryOperationResume) of an environment registered for delivery. As with
// a domain change, the outbox records them as asked and never reads them, and the request
// refuses one that is not in its canonical form, so the request digest a caller computes from
// the canonical bytes is the digest of what is recorded.
//
// The pause of an environment has no record of its own: it is the last pause or resume
// operation of the environment, by configuration_seq (DeliveryPauseState).

// ScaleConfiguration is the scale of one app: a fixed count (Replicas) or autoscaling
// (MinReplicas and MaxReplicas, with the utilization targets), never both. MinReplicas 0 with
// a MaxReplicas above it is scale to zero; there is no separate flag for it.
type ScaleConfiguration struct {
	App             string `json:"app"`
	Replicas        *int   `json:"replicas,omitempty"`
	MinReplicas     *int   `json:"min_replicas,omitempty"`
	MaxReplicas     *int   `json:"max_replicas,omitempty"`
	TargetCPUPct    *int   `json:"target_cpu_pct,omitempty"`
	TargetMemoryPct *int   `json:"target_memory_pct,omitempty"`
}

// PauseConfiguration is the configuration of a pause (Paused true) or a resume (Paused false).
// The field repeats the kind so a configuration read without its operation says what it did.
type PauseConfiguration struct {
	Paused bool `json:"paused"`
}

// DeliveryPauseState is the pause of an environment as its operations record it.
type DeliveryPauseState struct {
	// Requested: the last pause or resume that has not failed, been cancelled or superseded
	// is a pause. It is what the API answers: an environment asked to pause is paused for
	// its owner from the request on.
	Requested bool
	// Effective: the last pause or resume that succeeded is a pause. It is what a render
	// starts from, before the changes the starting operation carries.
	Effective bool
	// OperationRecorded: the operation the caller is about to ask for is already recorded,
	// so the request is a replay and answers that operation whatever the pause is now.
	OperationRecorded bool
}

var (
	// ErrDeliveryInvalidScaleConfiguration is returned for a scale configuration that is not
	// the contract above.
	ErrDeliveryInvalidScaleConfiguration = fmt.Errorf("invalid scale configuration: %w", ErrDeliveryInvalidRequest)
	// ErrDeliveryInvalidPauseConfiguration is returned for a pause or resume configuration
	// that is not the contract above, or whose Paused does not match its kind.
	ErrDeliveryInvalidPauseConfiguration = fmt.Errorf("invalid pause configuration: %w", ErrDeliveryInvalidRequest)
	// ErrDeliveryConfigurationNotCanonical is returned by the request for a scale, pause or
	// resume configuration that is valid but not in its canonical form.
	ErrDeliveryConfigurationNotCanonical = fmt.Errorf("the configuration is not canonical: %w", ErrDeliveryInvalidRequest)
)

// CanonicalScaleConfiguration checks c against the scale contract and returns its canonical
// bytes: the fields in declaration order, the unset ones left out, no space.
func CanonicalScaleConfiguration(c ScaleConfiguration) ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	return json.Marshal(c)
}

func (c ScaleConfiguration) check() error {
	negative := func(p *int) bool { return p != nil && *p < 0 }
	fixed := c.Replicas != nil
	auto := c.MinReplicas != nil || c.MaxReplicas != nil
	switch {
	case c.App == "":
		return fmt.Errorf("%w: no app", ErrDeliveryInvalidScaleConfiguration)
	case fixed == auto:
		return fmt.Errorf("%w: app %s: a fixed count (replicas) or autoscaling (min_replicas and max_replicas), exactly one",
			ErrDeliveryInvalidScaleConfiguration, c.App)
	case negative(c.Replicas) || negative(c.MinReplicas) || negative(c.MaxReplicas) ||
		negative(c.TargetCPUPct) || negative(c.TargetMemoryPct):
		return fmt.Errorf("%w: app %s: a negative count or target", ErrDeliveryInvalidScaleConfiguration, c.App)
	case fixed && (c.TargetCPUPct != nil || c.TargetMemoryPct != nil):
		return fmt.Errorf("%w: app %s: a fixed count takes no utilization target", ErrDeliveryInvalidScaleConfiguration, c.App)
	case auto && (c.MinReplicas == nil || c.MaxReplicas == nil):
		return fmt.Errorf("%w: app %s: autoscaling needs both min_replicas and max_replicas", ErrDeliveryInvalidScaleConfiguration, c.App)
	case auto && (*c.MaxReplicas < 1 || *c.MinReplicas > *c.MaxReplicas):
		return fmt.Errorf("%w: app %s: min_replicas %d and max_replicas %d are not 0 <= min <= max with max >= 1",
			ErrDeliveryInvalidScaleConfiguration, c.App, *c.MinReplicas, *c.MaxReplicas)
	}
	return nil
}

// CanonicalPauseConfiguration returns the canonical configuration of a pause or a resume.
func CanonicalPauseConfiguration(kind DeliveryOperationKind) ([]byte, error) {
	switch kind {
	case DeliveryOperationPause:
		return json.Marshal(PauseConfiguration{Paused: true})
	case DeliveryOperationResume:
		return json.Marshal(PauseConfiguration{Paused: false})
	}
	return nil, fmt.Errorf("%w: kind %q is neither a pause nor a resume", ErrDeliveryInvalidPauseConfiguration, kind)
}

// decodeStrict decodes raw into v, refusing an unknown field and anything after the value.
func decodeStrict(raw []byte, v any, invalid error) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", invalid, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: more than one JSON value", invalid)
	}
	return nil
}

// checkScaleConfiguration refuses a scale configuration that is invalid or not canonical.
func checkScaleConfiguration(raw []byte) error {
	var c ScaleConfiguration
	if err := decodeStrict(raw, &c, ErrDeliveryInvalidScaleConfiguration); err != nil {
		return err
	}
	canonical, err := CanonicalScaleConfiguration(c)
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, raw) {
		return ErrDeliveryConfigurationNotCanonical
	}
	return nil
}

// checkPauseConfiguration refuses a pause or resume configuration that is invalid, does not
// match its kind or is not canonical.
func checkPauseConfiguration(kind DeliveryOperationKind, raw []byte) error {
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil || present["paused"] == nil {
		return fmt.Errorf("%w: no paused field", ErrDeliveryInvalidPauseConfiguration)
	}
	var c PauseConfiguration
	if err := decodeStrict(raw, &c, ErrDeliveryInvalidPauseConfiguration); err != nil {
		return err
	}
	canonical, err := CanonicalPauseConfiguration(kind)
	if err != nil {
		return err
	}
	if c.Paused != (kind == DeliveryOperationPause) {
		return fmt.Errorf("%w: a %s with paused %t", ErrDeliveryInvalidPauseConfiguration, kind, c.Paused)
	}
	if !bytes.Equal(canonical, raw) {
		return ErrDeliveryConfigurationNotCanonical
	}
	return nil
}

// DeliveryEnvironmentHealth is what the environments list answers of an environment registered
// for delivery.
type DeliveryEnvironmentHealth struct {
	ProjectID, Environment string
	// Pause is the environment's pause. OperationRecorded is always false: no operation is
	// about to be asked for.
	Pause DeliveryPauseState
	// Components are the components of the last status the environment's cell reported for its
	// ACTIVE revision; ComponentsReported is false while the cell has reported none for it.
	Components         []DeliveryComponent
	ComponentsReported bool
}
