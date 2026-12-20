// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

import (
	"slices"
	"testing"
)

// argocd-secret in preprod comes from the platform secret through External Secrets, before
// Argo CD starts (#1002). The chart wrote it without server.secretkey, which argocd-server
// adds at its first start, and a controller that started first could not initialise its
// sharding.

func TestPreprodArgoCDChartDoesNotCreateArgoCDSecret(t *testing.T) {
	v := helmfileValues(t, "core.helmfile.yaml.gotmpl", "preprod", "argocd", preprodOutputs...)
	if got := dig(v, "configs", "secret", "createSecret"); got != false {
		t.Errorf("configs.secret.createSecret = %v, want false: the secret store writes argocd-secret", got)
	}
}

func TestPreprodArgoCDSecretMapsEveryKeyArgoCDReads(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "aws-secrets-manager", "infra/helm/aws-secrets-manager", preprodOutputs...)
	const platform = "loop-runtime/preprod/platform#"
	for name, want := range map[string]map[string]string{
		"argocd-secret": {
			"server.secretkey":    platform + "argocd-server-secretkey",
			"admin.password":      platform + "argocd-admin-password-bcrypt",
			"admin.passwordMtime": platform + "argocd-admin-password-mtime",
		},
		// The argocd-token seed logs in as admin with it to mint loop-runtime-api's token.
		"argocd-initial-admin-secret": {"password": platform + "argocd-admin-password"},
	} {
		es := renderedObject(t, rendered, "ExternalSecret", name)
		if es == nil {
			t.Errorf("no ExternalSecret %s", name)
			continue
		}
		if ns := dig(es, "metadata", "namespace"); ns != "argocd" {
			t.Errorf("%s is in namespace %v, want argocd", name, ns)
		}
		if got := dig(es, "spec", "target", "name"); got != name {
			t.Errorf("%s writes Secret %v", name, got)
		}
		// Argo CD watches the Secrets labelled part-of=argocd.
		if got := dig(es, "spec", "target", "template", "metadata", "labels", "app.kubernetes.io/part-of"); got != "argocd" {
			t.Errorf("%s: label app.kubernetes.io/part-of = %v, want argocd", name, got)
		}
		refs := externalSecretRefs(t, es)
		if len(refs) != len(want) {
			t.Errorf("%s maps %v, want exactly %v", name, refs, want)
		}
		for key, ref := range want {
			if refs[key] != ref {
				t.Errorf("%s: %s reads %q, want %q", name, key, refs[key], ref)
			}
		}
	}
}

// The store's release writes argocd-secret before Argo CD starts, so Argo CD's release needs
// it, and not the other way round.
func TestPreprodArgoCDStartsAfterItsSecretIsWritten(t *testing.T) {
	releases := builtReleases(t, preprodOutputs, "core.helmfile.yaml.gotmpl", "preprod")
	var argocd, store builtRelease
	for _, r := range releases {
		switch r.Name {
		case "argocd":
			argocd = r
		case "aws-secrets-manager":
			store = r
		}
	}
	if !slices.ContainsFunc(argocd.Needs, func(n string) bool { return needed(n, store) }) {
		t.Errorf("argocd needs %v, want aws-secrets-manager among them", argocd.Needs)
	}
	if slices.ContainsFunc(store.Needs, func(n string) bool { return needed(n, argocd) }) {
		t.Errorf("aws-secrets-manager needs argocd (%v): the cycle leaves Argo CD starting without its secret", store.Needs)
	}
}

// Staging keeps the Secret the chart writes until it moves to the store with a migration of
// its own: a new server key there would void the token loop-runtime-api holds.
func TestStagingArgoCDChartStillCreatesArgoCDSecret(t *testing.T) {
	v := helmfileValues(t, "core.helmfile.yaml.gotmpl", "staging", "argocd", stagingOutputs...)
	if got := dig(v, "configs", "secret", "createSecret"); got == false {
		t.Error("staging's argocd-secret moved to the store without a migration")
	}
}

// Argo CD writes the tokens of its accounts into argocd-secret, so External Secrets merges
// its keys into the Secret instead of owning it, and leaves the Secret in place when the
// ExternalSecret goes. Owning it, a refresh dropped loop-runtime-api's token and every API
// replica went unready.
func TestPreprodArgoCDSecretIsMergedNotOwned(t *testing.T) {
	rendered := helmfileTemplate(t, "core.helmfile.yaml.gotmpl", "preprod", "aws-secrets-manager", "infra/helm/aws-secrets-manager", preprodOutputs...)
	es := renderedObject(t, rendered, "ExternalSecret", "argocd-secret")
	if es == nil {
		t.Fatal("no ExternalSecret argocd-secret")
	}
	if got := dig(es, "spec", "target", "creationPolicy"); got != "Merge" {
		t.Errorf("creationPolicy = %v, want Merge: Argo CD keeps its account tokens in this Secret", got)
	}
	if got := dig(es, "spec", "target", "deletionPolicy"); got != "Retain" {
		t.Errorf("deletionPolicy = %v, want Retain", got)
	}
}
