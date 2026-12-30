// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// previewAddress is where every Traefik release serves the private preview entry point: the
// loopback of the pod, which only a port forward reaches (#1967). The cell operator asks a
// candidate instance there before it switches the stable route to it.
const previewAddress = "--entryPoints.preview.address=127.0.0.1:9002/tcp"

// Every Traefik release serves the preview entry point on the loopback alone: no Service port,
// no container port and no node port carries it. web and websecure are the default entry
// points, so a route that names none, as the platform's routes do, stays on them and never on
// preview, routerapi or metrics. The preview TLSOption asks no client certificate, beside
// the default one.
func TestEveryTraefikReleaseServesThePreviewEntryPointOnTheLoopbackAlone(t *testing.T) {
	type target struct{ env, helmfile string }
	var targets []target
	for _, helmfile := range []string{"core.helmfile.yaml.gotmpl", "cell.helmfile.yaml.gotmpl"} {
		targets = append(targets, target{"staging", helmfile}, target{"preprod", helmfile})
	}
	for _, tc := range targets {
		t.Run(tc.env+"/"+tc.helmfile, func(t *testing.T) {
			extraEnv := slices.Concat(helmfileBuildEnv, stagingOutputs, []string{"LOOP_RUNTIME_CELL_CONTEXT=cell-0"})
			if tc.env == "preprod" {
				extraEnv = slices.Concat(helmfileBuildEnv, preprodOutputsForCell("cell-0"))
			}
			out := renderThirdPartyRelease(t, tc.helmfile, tc.env, "traefik", extraEnv...)

			var args []string
			for _, d := range renderedObjectsOfKind(t, out, "Deployment") {
				if dig(d, "metadata", "name") != "traefik" {
					continue
				}
				containers, _ := dig(d, "spec", "template", "spec", "containers").([]any)
				for _, c := range containers {
					if m, ok := c.(map[string]any); ok && m["name"] == "traefik" {
						args = anyStrings(m["args"])
						ports, _ := m["ports"].([]any)
						for _, p := range ports {
							if n := dig(p, "containerPort"); n == 9002 {
								t.Errorf("the traefik container declares port 9002: %v", p)
							}
						}
					}
				}
			}
			if args == nil {
				t.Fatal("the traefik release renders no traefik container with arguments")
			}
			if !slices.Contains(args, previewAddress) {
				t.Errorf("the traefik container does not serve %s; its arguments:\n%s", previewAddress, strings.Join(args, "\n"))
			}
			var asDefault []string
			for _, a := range args {
				if name, ok := strings.CutPrefix(a, "--entryPoints."); ok && strings.HasSuffix(name, ".asDefault=true") {
					asDefault = append(asDefault, strings.TrimSuffix(name, ".asDefault=true"))
				}
			}
			if slices.Sort(asDefault); !slices.Equal(asDefault, []string{"web", "websecure"}) {
				t.Errorf("default entry points = %v, want [web websecure]: a route that names none would be served on the others too", asDefault)
			}
			for _, svc := range renderedObjectsOfKind(t, out, "Service") {
				ports, _ := dig(svc, "spec", "ports").([]any)
				for _, p := range ports {
					if dig(p, "name") == "preview" || dig(p, "targetPort") == 9002 || dig(p, "port") == 9002 {
						t.Errorf("Service %v carries the preview entry point: %v", dig(svc, "metadata", "name"), p)
					}
				}
			}
			option := renderedObject(t, out, "TLSOption", "preview")
			if option == nil {
				t.Fatal("the traefik release renders no TLSOption named preview")
			}
			if got := dig(option, "spec", "minVersion"); got != "VersionTLS12" {
				t.Errorf("TLSOption preview minVersion = %v, want VersionTLS12", got)
			}
			if got := dig(option, "spec", "clientAuth"); got != nil {
				t.Errorf("TLSOption preview asks a client certificate (%v): the operator's prober has none", got)
			}
		})
	}
}

// prod-host keeps its default TLSOption, which takes Cloudflare's client certificate alone,
// and has the preview one beside it.
func TestProdHostHasThePreviewTLSOptionBesideItsDefault(t *testing.T) {
	values := helmfileValues(t, "core.helmfile.yaml.gotmpl", prodHost, "traefik", environmentOutputs(prodHost)...)
	if got := dig(values, "tlsOptions", "default", "clientAuth", "clientAuthType"); got != "RequireAndVerifyClientCert" {
		t.Errorf("tlsOptions.default.clientAuth.clientAuthType = %v, want RequireAndVerifyClientCert", got)
	}
	if got := dig(values, "tlsOptions", "preview", "minVersion"); got != "VersionTLS12" {
		t.Errorf("tlsOptions.preview.minVersion = %v, want VersionTLS12", got)
	}
	if got := dig(values, "tlsOptions", "preview", "clientAuth"); got != nil {
		t.Errorf("tlsOptions.preview.clientAuth = %v, want none", got)
	}
	if args := anyStrings(dig(values, "additionalArguments")); !slices.Contains(args, previewAddress) {
		t.Errorf("prod-host's traefik does not serve %s: %v", previewAddress, args)
	}
}

// The cell operator asks a candidate on the port and names the TLSOption the admission
// policies chart gives it, and the router chart serves them: the two charts name the same
// port and option.
func TestTheCellOperatorAsksThePreviewEntryPointTheRouterServes(t *testing.T) {
	read := func(path string) map[string]any {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		var values map[string]any
		if err := yaml.Unmarshal(raw, &values); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return values
	}
	admission := read("charts/loop-runtime-admission-policies/values.yaml")
	router := read("infra/helm/traefik/values.yaml")
	port := dig(admission, "cellDelivery", "routerPreviewPort")
	if want := fmt.Sprintf("--entryPoints.%v.address=127.0.0.1:%v/tcp", dig(admission, "cellDelivery", "previewEntryPoint"), port); !slices.Contains(anyStrings(dig(router, "additionalArguments")), want) {
		t.Errorf("the router chart does not serve %s, the entry point and port the cell operator asks", want)
	}
	option, _ := dig(admission, "cellDelivery", "routerPreviewTLSOption").(string)
	if option == "" || dig(router, "tlsOptions", option) == nil {
		t.Errorf("the router chart has no TLSOption %q, the one a preview twin names", option)
	}
	if ns := dig(admission, "cellDelivery", "routerNamespace"); ns != "traefik" {
		t.Errorf("cellDelivery.routerNamespace = %v, want traefik, the router release's namespace", ns)
	}
}
