// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"regexp"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// namedInSnapshot collects what a cell's admission checks against the registration in the
// objects of a snapshot: the hosts of routes and certificates, and every Secret a
// certificate, a route or a pod names.
func namedInSnapshot(t *testing.T, raw []byte) (hosts, secrets []string) {
	t.Helper()
	hostRule := regexp.MustCompile("Host\\(`([^`]+)`\\)")
	addTo := func(set *[]string, v any) {
		if s, ok := v.(string); ok && s != "" && !slices.Contains(*set, s) {
			*set = append(*set, s)
		}
	}
	podSecrets := func(pod map[string]any) {
		for _, list := range []string{"containers", "initContainers"} {
			containers, _ := pod[list].([]any)
			for _, c := range containers {
				c := c.(map[string]any)
				envFrom, _ := c["envFrom"].([]any)
				for _, e := range envFrom {
					if ref, ok := e.(map[string]any)["secretRef"].(map[string]any); ok {
						addTo(&secrets, ref["name"])
					}
				}
				env, _ := c["env"].([]any)
				for _, e := range env {
					if from, ok := e.(map[string]any)["valueFrom"].(map[string]any); ok {
						if ref, ok := from["secretKeyRef"].(map[string]any); ok {
							addTo(&secrets, ref["name"])
						}
					}
				}
			}
		}
		volumes, _ := pod["volumes"].([]any)
		for _, v := range volumes {
			if s, ok := v.(map[string]any)["secret"].(map[string]any); ok {
				addTo(&secrets, s["secretName"])
			}
		}
		pulls, _ := pod["imagePullSecrets"].([]any)
		for _, p := range pulls {
			addTo(&secrets, p.(map[string]any)["name"])
		}
	}
	for _, o := range decodeSnapshot(t, raw).Objects {
		m := o.Manifest
		spec, _ := m["spec"].(map[string]any)
		switch m["kind"] {
		case "Certificate":
			addTo(&secrets, spec["secretName"])
			names, _ := spec["dnsNames"].([]any)
			for _, h := range names {
				addTo(&hosts, h)
			}
		case "IngressRoute":
			if tls, ok := spec["tls"].(map[string]any); ok {
				addTo(&secrets, tls["secretName"])
			}
			routes, _ := spec["routes"].([]any)
			for _, r := range routes {
				for _, h := range hostRule.FindAllStringSubmatch(r.(map[string]any)["match"].(string), -1) {
					addTo(&hosts, h[1])
				}
			}
		}
		if tmpl, ok := spec["template"].(map[string]any); ok {
			if pod, ok := tmpl["spec"].(map[string]any); ok {
				podSecrets(pod)
			}
		}
	}
	slices.Sort(hosts)
	slices.Sort(secrets)
	return hosts, secrets
}

// The registration authorizes exactly what the snapshot names: a host or a Secret it
// misses makes the cell refuse the release (#1884), and one it adds lets the cell admit an
// object no release of the environment asks for.
func TestAuthorizationOfIsExactlyWhatTheSnapshotNames(t *testing.T) {
	inputs := snapshotInputs()
	atEdge := inputs["direct-manual"]
	atEdge.Environment = "direct-edge"
	atEdge.CustomDomainTLSAtEdge = true
	inputs["direct-edge"] = atEdge
	cloudflare := inputs["direct-manual"]
	cloudflare.Environment = "direct-cf"
	cloudflare.Apps = slices.Clone(cloudflare.Apps)
	cloudflare.Apps[0].CustomDomains = []CustomDomainInput{{Domain: "cf.example.org", ID: "d2", CFManaged: true}}
	inputs["direct-cf"] = cloudflare
	unpinned := inputs["worker-autoscaled"]
	unpinned.Environment = "worker-unpinned"
	unpinned.EnvironmentSecretVersion = nil
	inputs["worker-unpinned"] = unpinned

	for name, in := range inputs {
		t.Run(name, func(t *testing.T) {
			wantHosts, wantSecrets := namedInSnapshot(t, mustSnapshot(t, in))
			got, err := AuthorizationOf(in)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Hosts, wantHosts) {
				t.Errorf("hosts = %v, the snapshot names %v", got.Hosts, wantHosts)
			}
			if !slices.Equal(got.Secrets, wantSecrets) {
				t.Errorf("secrets = %v, the snapshot names %v", got.Secrets, wantSecrets)
			}
		})
	}
}

// The registration of a platform host app: its host and the certificate Secret the cell's
// issuer writes, named after the project so no other app's name reaches it. A worker has
// neither, and a run renders nothing.
func TestAuthorizationOfAnAppIsItsHostAndCertificateSecret(t *testing.T) {
	got, err := AuthorizationOf(RenderInput{
		TenantID: "tn-a", ProjectID: "shop", Environment: "production", BaseDomain: "apps.example",
		Apps: []AppManifestInput{{Name: "web", Type: ServiceTypeServer}, {Name: "jobs", Type: ServiceTypeWorker}, {Name: "nightly", Type: ServiceTypeRun}},
	})
	if err != nil {
		t.Fatal(err)
	}
	host := naming.AppHostname("tn-a", "shop", "web", "production", "apps.example")
	if !slices.Equal(got.Hosts, []string{host}) || !slices.Equal(got.Secrets, []string{"tls-shop-web"}) {
		t.Fatalf("authorization = %+v, want host %s and Secret tls-shop-web only", got, host)
	}
}

func TestAuthorizationOfRefusesAnAppItCannotName(t *testing.T) {
	if _, err := AuthorizationOf(RenderInput{TenantID: "tn-a", ProjectID: "shop", Environment: "production", BaseDomain: "apps.example",
		Apps: []AppManifestInput{{Name: "", Type: ServiceTypeServer}}}); err == nil {
		t.Fatal("an app without a name was authorized")
	}
}
