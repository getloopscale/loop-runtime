// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// SecretVersionPin is the secret version of one scope a release runs with: the environment's
// secrets, set without an app, or one app's. A version never changes once recorded
// (migration 000114), so the revision that pins it starts the same values whenever the cell
// applies or restores it. The pin carries the version's identity and the names it holds,
// never a value: the cell's ExternalSecret reads each value from the broker by version.
type SecretVersionPin struct {
	// ID is the version's UUID, in canonical lowercase form.
	ID string
	// Names are the secrets the version holds.
	Names []string
}

// ErrDeclaredSecretNotSet: an app declares a secret that no pinned version holds. Its pods
// would wait for the value forever, since a value set later is another version that this
// revision does not pin.
var ErrDeclaredSecretNotSet = errors.New("an app declares a secret that is not set")

// ErrPinnedSecretOutsideSnapshot: only a snapshot delivers a pinned secret version. The
// GitOps render mounts the Secret the secret sync keeps current, and would drop the pin.
var ErrPinnedSecretOutsideSnapshot = errors.New("a pinned secret version is delivered by a snapshot only")

// The ClusterSecretStore of user secrets: its webhook provider calls the broker's
// /internal/v1/secret-fetch/{tenant}/{secret}, as the secret sync's ExternalSecrets do.
const userSecretStore = "loop-runtime-broker"

// secretVersionIDPattern is the canonical UUID the broker takes as a version in a property.
var secretVersionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// secretNamePattern is the name rule of secretshttp (secretNameRegex): a name never holds the
// dot that separates it from the version in the broker's property.
var secretNamePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// pinnedSecretName is the ExternalSecret, and the Secret it creates, of one app's copy of a
// pinned version. Each app's workload holds its own copy, so a workload restored alone has
// the values it ran with; the version's UUID tells the copies of two versions apart.
func pinnedSecretName(projectID, app string, pin *SecretVersionPin) string {
	return resourceName(projectID, app) + "-secrets-" + pin.ID
}

// appSecretPins are the pins an app runs with: the environment's, then the app's, so the
// app's value wins on a shared name as in the GitOps render.
func appSecretPins(input RenderInput, app AppManifestInput) []*SecretVersionPin {
	var pins []*SecretVersionPin
	for _, p := range []*SecretVersionPin{input.EnvironmentSecretVersion, app.SecretVersion} {
		if p != nil {
			pins = append(pins, p)
		}
	}
	return pins
}

func hasSecretPins(input RenderInput) bool {
	if input.EnvironmentSecretVersion != nil {
		return true
	}
	for _, app := range input.Apps {
		if app.SecretVersion != nil {
			return true
		}
	}
	return false
}

// checkSecretPins refuses a pin that is not a version, and an app that declares a secret no
// pin of it holds.
func checkSecretPins(input RenderInput) error {
	check := func(scope string, p *SecretVersionPin) error {
		if p == nil {
			return nil
		}
		if !secretVersionIDPattern.MatchString(p.ID) {
			return fmt.Errorf("%w: the secret version of %s is %q, not a canonical UUID", ErrSnapshotInvalid, scope, p.ID)
		}
		if len(p.Names) == 0 {
			return fmt.Errorf("%w: the secret version %s of %s holds no secret", ErrSnapshotInvalid, p.ID, scope)
		}
		for i, name := range p.Names {
			if !secretNamePattern.MatchString(name) {
				return fmt.Errorf("%w: the secret version %s of %s holds the name %q", ErrSnapshotInvalid, p.ID, scope, name)
			}
			if slices.Contains(p.Names[:i], name) {
				return fmt.Errorf("%w: the secret version %s of %s holds %s twice", ErrSnapshotInvalid, p.ID, scope, name)
			}
		}
		return nil
	}
	if err := check("the environment", input.EnvironmentSecretVersion); err != nil {
		return err
	}
	for _, app := range input.Apps {
		if err := check("app "+app.Name, app.SecretVersion); err != nil {
			return err
		}
		pins := appSecretPins(input, app)
		for _, declared := range app.Secrets {
			if !slices.ContainsFunc(pins, func(p *SecretVersionPin) bool { return slices.Contains(p.Names, declared) }) {
				return fmt.Errorf("%w: app %s declares %s, which no pinned version holds", ErrDeclaredSecretNotSet, app.Name, declared)
			}
		}
	}
	return nil
}

// pinnedSecretEnvFrom mounts the Secret of each pin, none of them optional: the workload's
// own ExternalSecret creates it, and a pod that started without it would run without values
// the revision pins.
func pinnedSecretEnvFrom(ri renderScope, app AppManifestInput) []k8sEnvFromSource {
	var out []k8sEnvFromSource
	for _, p := range appSecretPins(ri.RenderInput, app) {
		out = append(out, k8sEnvFromSource{SecretRef: k8sSecretRef{Name: pinnedSecretName(ri.ProjectID, app.Name, p)}})
	}
	return out
}

// pinnedSecretObjects are the ExternalSecrets of an app's workload, one per pin. Each reads
// its version's values once (refreshPolicy CreatedOnce): the version never changes, so a
// refresh could only find it revoked, and a running pod keeps the values it started with.
// The Secret is the ExternalSecret's (creationPolicy Owner), so it leaves with the workload.
func pinnedSecretObjects(ri renderScope, app AppManifestInput) ([]map[string]any, error) {
	var out []map[string]any
	for _, p := range appSecretPins(ri.RenderInput, app) {
		names := slices.Clone(p.Names)
		slices.Sort(names)
		data := make([]map[string]any, 0, len(names))
		for _, name := range names {
			data = append(data, map[string]any{
				"secretKey": name,
				"remoteRef": map[string]any{
					"key":              ri.TenantID,
					"property":         name + "." + p.ID,
					"decodingStrategy": "Base64",
				},
			})
		}
		name := pinnedSecretName(ri.ProjectID, app.Name, p)
		m, err := snapshotManifestOf(map[string]any{
			"apiVersion": "external-secrets.io/v1",
			"kind":       "ExternalSecret",
			"metadata":   map[string]any{"name": name, "namespace": ri.ns},
			"spec": map[string]any{
				"refreshPolicy":  "CreatedOnce",
				"secretStoreRef": map[string]any{"name": userSecretStore, "kind": "ClusterSecretStore"},
				"target":         map[string]any{"name": name, "creationPolicy": "Owner"},
				"data":           data,
			},
		})
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}
