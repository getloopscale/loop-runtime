// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"slices"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// pausedServices are the rendered Services named PausedService.
func pausedServices(t *testing.T, rendered string) []k8sExternalNameService {
	t.Helper()
	var found []k8sExternalNameService
	for _, doc := range docsOfKind(t, rendered, "Service") {
		var svc k8sExternalNameService
		if err := sigsyaml.Unmarshal([]byte(doc), &svc); err != nil {
			t.Fatalf("parse Service: %v", err)
		}
		if svc.Metadata.Name == PausedService {
			found = append(found, svc)
		}
	}
	return found
}

// The route of a paused app reaches the paused responder through an ExternalName Service of
// its own namespace, as the route of an app at zero reaches the interceptor. The render writes
// that Service once for an environment with a server, whatever its scale, and none for an
// environment of workers, which have no route.
func TestAPausedAppIsReachedThroughAServiceOfTheEnvironment(t *testing.T) {
	input := baseInput()
	zero := scaleToZeroServer()
	zero.Name = "web"
	input.Apps = []AppManifestInput{
		{Name: "api", Type: "server", Port: 8080, ImageRef: "reg:5000/acme/webapp:abc123"},
		zero,
		{Name: "processor", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"},
	}
	found := pausedServices(t, mustRender(t, input))
	if len(found) != 1 {
		t.Fatalf("rendered %d Services named %s for two servers, want 1", len(found), PausedService)
	}
	svc := found[0]
	ns := routesOf(t, input)[0].Metadata.Namespace
	if svc.Metadata.Namespace != ns || svc.Spec.Type != "ExternalName" ||
		svc.Spec.ExternalName != "loop-runtime-paused.loop-runtime-system.svc.cluster.local" ||
		len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 8080 {
		t.Fatalf("Service %+v, want an ExternalName to the paused responder on 8080 in %s", svc, ns)
	}

	workers := baseInput()
	workers.Apps = []AppManifestInput{{Name: "processor", Type: "worker", ImageRef: "reg:5000/acme/webapp:abc123"}}
	if found := pausedServices(t, mustRender(t, workers)); len(found) != 0 {
		t.Fatalf("rendered %d Services named %s for an environment of workers, want none", len(found), PausedService)
	}
}

// The paused Service, which every server of the environment shares, is one object of the routes
// of the server with the smallest name, whatever the order of the apps; the interceptor's
// Service keeps hanging from the smallest app behind the interceptor.
func TestSnapshotHangsThePausedServiceFromOneRoutesUnit(t *testing.T) {
	in := cellDeliveryModalities()["direct-scale-to-zero"]
	fixed := in.Apps[0]
	fixed.Name = "aa-api"
	fixed.CustomDomains = nil
	fixed.Autoscaling = nil
	in.Apps = append(slices.Clone(in.Apps), fixed)
	reordered := in
	reordered.Apps = []AppManifestInput{in.Apps[1], in.Apps[0]}
	first := mustSnapshot(t, in)
	if got := mustSnapshot(t, reordered); !bytes.Equal(first, got) {
		t.Fatal("the same apps in another order give another encoding")
	}
	roots := map[string][]string{}
	for _, o := range decodeSnapshot(t, first).Objects {
		meta, _ := o.Manifest["metadata"].(map[string]any)
		if name, _ := meta["name"].(string); o.Manifest["kind"] == "Service" && (name == PausedService || name == InterceptorService) {
			roots[name] = append(roots[name], o.Root)
		}
	}
	if want := resourceName(in.ProjectID, "aa-api") + "-routes"; !slices.Equal(roots[PausedService], []string{want}) {
		t.Fatalf("the paused Service hangs from %v, want once from %s", roots[PausedService], want)
	}
	if want := resourceName(in.ProjectID, in.Apps[0].Name) + "-routes"; !slices.Equal(roots[InterceptorService], []string{want}) {
		t.Fatalf("the interceptor's Service hangs from %v, want once from %s", roots[InterceptorService], want)
	}
}
