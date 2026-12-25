// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	envSecretVersion  = "0b7e4f7a-2d1c-4c3e-9a51-7f0e6d1c2b3a"
	appSecretVersion  = "5f0c9b8e-6a4d-4e2f-8b17-3c9d0e1f2a4b"
	nextSecretVersion = "9c1d2e3f-4a5b-4c6d-8e7f-0a1b2c3d4e5f"
)

// pinnedInput is an environment with a server that has secrets of its own and a worker that
// runs with the environment's.
func pinnedInput() RenderInput {
	in := snapshotInputs()["canary-mixed"]
	in.EnvironmentSecretVersion = &SecretVersionPin{ID: envSecretVersion, Names: []string{"LOG_TOKEN", "SHARED_KEY"}}
	in.Apps = slices.Clone(in.Apps)
	for i := range in.Apps {
		in.Apps[i].SecretVersion = nil
		if in.Apps[i].Name == "api" {
			in.Apps[i].SecretVersion = &SecretVersionPin{ID: appSecretVersion, Names: []string{"SHARED_KEY", "DATABASE_URL"}}
		}
	}
	return in
}

type snapshotObjectView struct {
	root     string
	manifest map[string]any
}

func objectsOfKind(s decodedSnapshot, kind string) map[string]snapshotObjectView {
	out := map[string]snapshotObjectView{}
	for _, o := range s.Objects {
		if o.Manifest["kind"] == kind {
			out[objectName(o.Manifest)] = snapshotObjectView{o.Root, o.Manifest}
		}
	}
	return out
}

func envFromNames(t *testing.T, deployment map[string]any) []string {
	t.Helper()
	spec := deployment["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	var names []string
	for _, c := range spec["containers"].([]any) {
		envFrom, _ := c.(map[string]any)["envFrom"].([]any)
		for _, e := range envFrom {
			ref := e.(map[string]any)["secretRef"].(map[string]any)
			if _, optional := ref["optional"]; optional {
				t.Errorf("envFrom %v is optional: the workload's ExternalSecret creates the Secret it pins", ref)
			}
			names = append(names, ref["name"].(string))
		}
	}
	return names
}

// Each app's workload holds an ExternalSecret per secret version it runs with, read once,
// by version, from the tenant's path, and its pods mount the Secrets of those versions and
// no other: the value the release recorded is the value its pods start with.
func TestSnapshotPinsTheSecretVersionOfEachApp(t *testing.T) {
	s := decodeSnapshot(t, mustSnapshot(t, pinnedInput()))
	externalSecrets := objectsOfKind(s, "ExternalSecret")
	deployments := objectsOfKind(s, "Deployment")

	want := map[string]struct {
		workload string
		versions []string
		names    map[string][]string
	}{
		"shop-api": {"shop-api-workload", []string{envSecretVersion, appSecretVersion},
			map[string][]string{envSecretVersion: {"LOG_TOKEN", "SHARED_KEY"}, appSecretVersion: {"DATABASE_URL", "SHARED_KEY"}}},
		"shop-web":  {"shop-web-workload", []string{envSecretVersion}, map[string][]string{envSecretVersion: {"LOG_TOKEN", "SHARED_KEY"}}},
		"shop-jobs": {"shop-jobs-workload", []string{envSecretVersion}, map[string][]string{envSecretVersion: {"LOG_TOKEN", "SHARED_KEY"}}},
	}
	held := 0
	for component, w := range want {
		var mounted []string
		for _, version := range w.versions {
			name := component + "-secrets-" + version
			mounted = append(mounted, name)
			es, ok := externalSecrets[name]
			if !ok {
				t.Fatalf("no ExternalSecret %s; the snapshot holds %v", name, keys(externalSecrets))
			}
			held++
			if es.root != w.workload {
				t.Errorf("ExternalSecret %s hangs from %s, want the workload %s", name, es.root, w.workload)
			}
			spec := es.manifest["spec"].(map[string]any)
			if spec["refreshPolicy"] != "CreatedOnce" {
				t.Errorf("%s refreshPolicy %v, want CreatedOnce: a pinned version is read once", name, spec["refreshPolicy"])
			}
			if _, ok := spec["refreshInterval"]; ok {
				t.Errorf("%s carries a refreshInterval", name)
			}
			store := spec["secretStoreRef"].(map[string]any)
			if store["name"] != "loop-runtime-broker" || store["kind"] != "ClusterSecretStore" {
				t.Errorf("%s reads from %v", name, store)
			}
			target := spec["target"].(map[string]any)
			if target["name"] != name || target["creationPolicy"] != "Owner" {
				t.Errorf("%s target %v, want its own Secret %s with creationPolicy Owner", name, target, name)
			}
			var got []string
			for _, d := range spec["data"].([]any) {
				entry := d.(map[string]any)
				ref := entry["remoteRef"].(map[string]any)
				key := entry["secretKey"].(string)
				got = append(got, key)
				if ref["key"] != "tenant-a" || ref["property"] != key+"."+version || ref["decodingStrategy"] != "Base64" {
					t.Errorf("%s reads %s from %v, want key tenant-a and property %s.%s", name, key, ref, key, version)
				}
			}
			if !slices.Equal(got, w.names[version]) {
				t.Errorf("%s holds %v, want %v", name, got, w.names[version])
			}
		}
		d, ok := deployments[component]
		if !ok {
			t.Fatalf("no Deployment %s", component)
		}
		if got := envFromNames(t, d.manifest); !slices.Equal(got, mounted) {
			t.Errorf("Deployment %s mounts %v, want %v", component, got, mounted)
		}
	}
	if held != len(externalSecrets) {
		t.Errorf("the snapshot holds %d ExternalSecrets, want %d: %v", len(externalSecrets), held, keys(externalSecrets))
	}
}

// An app with no pinned version mounts no Secret: there is nothing for it to wait for.
func TestSnapshotWithoutSecretVersionsMountsNoSecret(t *testing.T) {
	in := snapshotInputs()["worker-autoscaled"]
	in.EnvironmentSecretVersion = nil
	s := decodeSnapshot(t, mustSnapshot(t, in))
	if es := objectsOfKind(s, "ExternalSecret"); len(es) != 0 {
		t.Errorf("ExternalSecrets %v without a pinned version", keys(es))
	}
	for name, d := range objectsOfKind(s, "Deployment") {
		if got := envFromNames(t, d.manifest); len(got) != 0 {
			t.Errorf("Deployment %s mounts %v", name, got)
		}
	}
}

// No object of a snapshot holds a secret's value: no Secret, no inline data, and the
// ExternalSecrets name each value by tenant, name and version alone.
func TestSnapshotCarriesNoSecretValue(t *testing.T) {
	inputs := snapshotInputs()
	inputs["pinned"] = pinnedInput()
	for name, in := range inputs {
		s := decodeSnapshot(t, mustSnapshot(t, in))
		for _, o := range s.Objects {
			kind, objName := o.Manifest["kind"], objectName(o.Manifest)
			if kind == "Secret" {
				t.Errorf("%s: the snapshot holds Secret %s", name, objName)
			}
			if path, ok := findKey(o.Manifest, "stringData"); ok {
				t.Errorf("%s: %s %s holds %s", name, kind, objName, path)
			}
			if kind != "ExternalSecret" {
				continue
			}
			spec := o.Manifest["spec"].(map[string]any)
			if got := sortedKeys(spec); !slices.Equal(got, []string{"data", "refreshPolicy", "secretStoreRef", "target"}) {
				t.Errorf("%s: ExternalSecret %s spec has %v", name, objName, got)
			}
			if got := sortedKeys(spec["target"].(map[string]any)); !slices.Equal(got, []string{"creationPolicy", "name"}) {
				t.Errorf("%s: ExternalSecret %s target has %v", name, objName, got)
			}
			for _, d := range spec["data"].([]any) {
				entry := d.(map[string]any)
				if got := sortedKeys(entry); !slices.Equal(got, []string{"remoteRef", "secretKey"}) {
					t.Errorf("%s: ExternalSecret %s entry has %v", name, objName, got)
				}
				if got := sortedKeys(entry["remoteRef"].(map[string]any)); !slices.Equal(got, []string{"decodingStrategy", "key", "property"}) {
					t.Errorf("%s: ExternalSecret %s remoteRef has %v", name, objName, got)
				}
			}
		}
	}
}

// A secret set after a release is another version: the next revision pins it, and the
// workload of the app runs a new instance, while the previous revision keeps its own.
func TestSecretChangeReachesTheNextRevision(t *testing.T) {
	before := mustSnapshot(t, pinnedInput())
	changed := pinnedInput()
	changed.Apps[slices.IndexFunc(changed.Apps, func(a AppManifestInput) bool { return a.Name == "api" })].SecretVersion =
		&SecretVersionPin{ID: nextSecretVersion, Names: []string{"SHARED_KEY", "DATABASE_URL"}}
	after := mustSnapshot(t, changed)
	if rootContent(t, before, "shop-api-workload") == rootContent(t, after, "shop-api-workload") {
		t.Error("a new secret version of api leaves its workload content unchanged: the cell would reuse the instance that runs the old values")
	}
	for _, unchanged := range []string{"shop-web-workload", "shop-jobs-workload"} {
		if rootContent(t, before, unchanged) != rootContent(t, after, unchanged) {
			t.Errorf("a new secret version of api changes %s", unchanged)
		}
	}
	es := objectsOfKind(decodeSnapshot(t, after), "ExternalSecret")
	if _, ok := es["shop-api-secrets-"+nextSecretVersion]; !ok {
		t.Errorf("the next revision does not pin version %s: %v", nextSecretVersion, keys(es))
	}
	if _, ok := es["shop-api-secrets-"+appSecretVersion]; ok {
		t.Errorf("the next revision still holds version %s", appSecretVersion)
	}

	env := pinnedInput()
	env.EnvironmentSecretVersion = &SecretVersionPin{ID: nextSecretVersion, Names: []string{"LOG_TOKEN", "SHARED_KEY"}}
	afterEnv := mustSnapshot(t, env)
	for _, moved := range []string{"shop-api-workload", "shop-web-workload", "shop-jobs-workload"} {
		if rootContent(t, before, moved) == rootContent(t, afterEnv, moved) {
			t.Errorf("a new environment secret version leaves %s unchanged", moved)
		}
	}
}

// An app that declares a secret no pinned version holds is refused when the revision is
// recorded: its pods would wait for a value this revision can never deliver.
func TestSnapshotRefusesADeclaredSecretThatIsNotSet(t *testing.T) {
	in := pinnedInput()
	i := slices.IndexFunc(in.Apps, func(a AppManifestInput) bool { return a.Name == "api" })
	in.Apps[i].SecretVersion = nil
	_, err := RenderSnapshot(in)
	if !errors.Is(err, ErrDeclaredSecretNotSet) || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("RenderSnapshot = %v, want ErrDeclaredSecretNotSet naming DATABASE_URL", err)
	}

	// The environment's version holds it: the app runs with that one.
	in.EnvironmentSecretVersion = &SecretVersionPin{ID: envSecretVersion, Names: []string{"DATABASE_URL"}}
	if _, err := RenderSnapshot(in); err != nil {
		t.Fatalf("RenderSnapshot with the environment's version holding the declared secret: %v", err)
	}
}

func TestSnapshotRefusesAPinThatIsNotAVersion(t *testing.T) {
	cases := map[string]SecretVersionPin{
		"an id that is not a UUID":    {ID: "7", Names: []string{"A"}},
		"an uppercase UUID":           {ID: strings.ToUpper(appSecretVersion), Names: []string{"A"}},
		"a version without secrets":   {ID: appSecretVersion},
		"a name the API never stores": {ID: appSecretVersion, Names: []string{"A.B"}},
		"a name held twice":           {ID: appSecretVersion, Names: []string{"A", "A"}},
	}
	for name, pin := range cases {
		in := pinnedInput()
		in.Apps[0].SecretVersion = &pin
		in.Apps[0].Secrets = nil
		if _, err := RenderSnapshot(in); !errors.Is(err, ErrSnapshotInvalid) {
			t.Errorf("%s: RenderSnapshot = %v, want ErrSnapshotInvalid", name, err)
		}
	}
	in := pinnedInput()
	in.Apps[0].SecretVersion = &SecretVersionPin{ID: envSecretVersion, Names: []string{"A"}}
	in.Apps[0].Secrets = nil
	if _, err := RenderSnapshot(in); !errors.Is(err, ErrSnapshotInvalid) {
		t.Errorf("an app pinning the environment's version: RenderSnapshot = %v, want ErrSnapshotInvalid", err)
	}
}

// The GitOps render mounts the Secrets the secret sync keeps current. A pin given to it would
// be dropped, so it refuses one rather than deliver values the release did not record.
func TestRenderDocsRefusesAPinnedSecretVersion(t *testing.T) {
	in := cellDeliveryModalities()["direct-manual"]
	in.EnvironmentSecretVersion = &SecretVersionPin{ID: envSecretVersion, Names: []string{"A"}}
	if _, err := RenderDocs(in); !errors.Is(err, ErrPinnedSecretOutsideSnapshot) {
		t.Errorf("RenderDocs with an environment pin = %v, want ErrPinnedSecretOutsideSnapshot", err)
	}
	in = cellDeliveryModalities()["direct-manual"]
	in.Apps = slices.Clone(in.Apps)
	in.Apps[0].SecretVersion = &SecretVersionPin{ID: appSecretVersion, Names: []string{"DATABASE_URL"}}
	if _, err := RenderDocs(in); !errors.Is(err, ErrPinnedSecretOutsideSnapshot) {
		t.Errorf("RenderDocs with an app pin = %v, want ErrPinnedSecretOutsideSnapshot", err)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortedKeys(m map[string]any) []string { return keys(m) }

// findKey returns the path of the first field named one of names, at any depth.
func findKey(v any, names ...string) (string, bool) {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range keys(v) {
			if slices.Contains(names, k) {
				return k, true
			}
			if p, ok := findKey(v[k], names...); ok {
				return k + "." + p, true
			}
		}
	case []any:
		for _, e := range v {
			if p, ok := findKey(e, names...); ok {
				return "[]." + p, true
			}
		}
	}
	return "", false
}
