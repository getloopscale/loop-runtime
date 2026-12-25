// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package naming

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

const identityTestTenant = "tn-0123456789abcdef"

// composedTriple is one composer that names a (tenant, project, environment) triple.
type composedTriple struct {
	name    string
	compose func(tenant, project, env string) (string, error)
}

var tripleComposers = []composedTriple{
	{"Namespace", Namespace},
	{"EnvironmentCRName", EnvironmentCRName},
	{"ArgoAppName", ArgoAppName},
	{"AppSubdomain", func(t, p, e string) (string, error) { return AppSubdomain(t, p, "web", e), nil }},
}

func mustCompose(t *testing.T, c composedTriple, tenant, project, env string) string {
	t.Helper()
	got, err := c.compose(tenant, project, env)
	if err != nil {
		t.Fatalf("%s(%q, %q, %q): %v", c.name, tenant, project, env, err)
	}
	return got
}

// The pair from getloopscale/loop-runtime#1387: the project and the environment
// split at a different hyphen. Joined with a hyphen, both read
// "shop-staging-validate", and they used to share one namespace, one Environment CR
// and one Argo CD Application.
func TestComposedNamesOfAProjectAndEnvironmentSplitAtAnotherHyphenDiffer(t *testing.T) {
	for _, c := range tripleComposers {
		a := mustCompose(t, c, identityTestTenant, "shop", "staging-validate")
		b := mustCompose(t, c, identityTestTenant, "shop-staging", "validate")
		if a == b {
			t.Errorf("%s: (shop, staging-validate) and (shop-staging, validate) both compose %q", c.name, a)
		}
	}
}

// The hostname joins four parts, so the app name can move a hyphen too: project
// "shop" with app "api-v2" against project "shop-api" with app "v2".
func TestAppSubdomainsOfAProjectAndAppSplitAtAnotherHyphenDiffer(t *testing.T) {
	a := AppSubdomain(identityTestTenant, "shop", "api-v2", "production")
	b := AppSubdomain(identityTestTenant, "shop-api", "v2", "production")
	if a == b {
		t.Fatalf("(shop, api-v2) and (shop-api, v2) both compose the subdomain %q", a)
	}
	c := AppSubdomain(identityTestTenant, "shop", "api", "v2-production")
	d := AppSubdomain(identityTestTenant, "shop", "api-v2", "production")
	if c == d {
		t.Fatalf("(api, v2-production) and (api-v2, production) both compose the subdomain %q", c)
	}
}

// Truncating the readable part used to be the whole name (#796): two apps whose
// names differ only past the 63rd character shared a hostname.
func TestAppSubdomainsThatDifferOnlyPastTheLengthLimitDiffer(t *testing.T) {
	long := strings.Repeat("a", 60)
	a := AppSubdomain(identityTestTenant, "shop", long+"-one", "production")
	b := AppSubdomain(identityTestTenant, "shop", long+"-two", "production")
	if a == b {
		t.Fatalf("two apps that differ past the limit both compose %q", a)
	}
}

// Tenant ids are not all one shape: the bootstrap path mints "tn-<slug>". With a
// project and environment made of a repeated "b-", the tenants "tn-a" and "tn-a-b"
// give the same readable text after truncation, so only the tenant inside the hash
// tells the names apart.
func TestComposedNamesOfTenantsWhereOneIdExtendsTheOtherDiffer(t *testing.T) {
	project := strings.TrimSuffix(strings.Repeat("b-", 30), "-")
	for _, c := range tripleComposers {
		a := mustCompose(t, c, "tn-a", project, "b")
		b := mustCompose(t, c, "tn-a-b", project, "b")
		if a == b {
			t.Errorf("%s: tenants tn-a and tn-a-b both compose %q", c.name, a)
		}
	}
}

// A preview's subdomain is the hostname the renderer gives its entry app, so the
// URL the API reports is the host Traefik routes.
func TestPreviewSubdomainIsTheAppSubdomainOfThePreviewEnvironment(t *testing.T) {
	got := PreviewSubdomain(identityTestTenant, "shop", "web", 42)
	want := AppSubdomain(identityTestTenant, "shop", "web", PreviewEnvName(42))
	if got != want {
		t.Fatalf("PreviewSubdomain = %q, want the app subdomain %q", got, want)
	}
}

func TestPreviewSubdomainsOfAProjectAndEntryAppSplitAtAnotherHyphenDiffer(t *testing.T) {
	a := PreviewSubdomain(identityTestTenant, "shop", "api-v2", 7)
	b := PreviewSubdomain(identityTestTenant, "shop-api", "v2", 7)
	if a == b {
		t.Fatalf("(shop, api-v2) and (shop-api, v2) both compose the preview subdomain %q", a)
	}
	withoutApp := PreviewSubdomain(identityTestTenant, "shop-api", "", 7)
	withApp := PreviewSubdomain(identityTestTenant, "shop", "api", 7)
	if withoutApp == withApp {
		t.Fatalf("a preview without an entry app and one with app %q both compose %q", "api", withApp)
	}
}

// The namespace keeps the tenant verbatim after the platform prefix: Argo CD
// AppProjects, dashboards and alerts select tenant namespaces by that prefix.
func TestNamespaceStartsWithThePlatformPrefixAndTheWholeTenant(t *testing.T) {
	ns := mustCompose(t, tripleComposers[0], identityTestTenant, strings.Repeat("p", 40), strings.Repeat("e", 40))
	if want := "loop-runtime-" + identityTestTenant + "-"; !strings.HasPrefix(ns, want) {
		t.Fatalf("Namespace = %q, want the prefix %q", ns, want)
	}
}

// Pinned values: a change to the hash input, its encoding or its length moves every
// namespace on every cell, so it has to show up as a failing test.
func TestComposedNamesArePinned(t *testing.T) {
	cases := []struct {
		name string
		got  func() (string, error)
		want string
	}{
		{"Namespace", func() (string, error) { return Namespace(identityTestTenant, "shop", "staging-validate") },
			"loop-runtime-tn-0123456789abcdef-shop-staging-vali-njhu4l2ltwep"},
		{"EnvironmentCRName", func() (string, error) { return EnvironmentCRName(identityTestTenant, "shop", "staging-validate") },
			"tn-0123456789abcdef-shop-staging-validate-njhu4l2ltwep"},
		{"AppSubdomain", func() (string, error) { return AppSubdomain(identityTestTenant, "shop", "web", "production"), nil },
			"tn-0123456789abcdef-shop-web-production-acztsfc2ym2h"},
	}
	for _, c := range cases {
		got, err := c.got()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s = %q, want %q", c.name, got, c.want)
		}
	}
}

var identitySuffix = regexp.MustCompile(`-[a-z2-7]{12}$`)

// Property over random names: every composed name is a valid DNS label of at most
// 63 characters, ends in the 12-character identity, is the same on every call, and
// two different triples never share it, however their hyphens fall.
func TestProperty_ComposedNamesAreValidStableAndInjective(t *testing.T) {
	rng := rand.New(rand.NewSource(1387))
	words := []string{"a", "b", "shop", "staging", "validate", "api", "v2", "x", "production"}
	randomJoined := func() []string {
		n := 2 + rng.Intn(5)
		parts := make([]string, n)
		for i := range parts {
			parts[i] = words[rng.Intn(len(words))]
		}
		return parts
	}
	for _, c := range tripleComposers {
		seen := map[string]string{}
		for i := 0; i < 3000; i++ {
			parts := randomJoined()
			cut := 1 + rng.Intn(len(parts)-1)
			project, env := strings.Join(parts[:cut], "-"), strings.Join(parts[cut:], "-")
			key := project + "/" + env
			got := mustCompose(t, c, identityTestTenant, project, env)
			if err := ValidateKubernetesName(got); err != nil {
				t.Fatalf("%s(%q, %q) = %q is not a DNS label: %v", c.name, project, env, got, err)
			}
			if !identitySuffix.MatchString(got) {
				t.Fatalf("%s(%q, %q) = %q does not end in a 12-character identity", c.name, project, env, got)
			}
			if again := mustCompose(t, c, identityTestTenant, project, env); again != got {
				t.Fatalf("%s(%q, %q) is not stable: %q then %q", c.name, project, env, got, again)
			}
			if other, ok := seen[got]; ok && other != key {
				t.Fatalf("%s: %s and %s both compose %q", c.name, other, key, got)
			}
			seen[got] = key
		}
	}
}

func TestIdentityHashSeparatesItsParts(t *testing.T) {
	if IdentityHash("a-b", "c") == IdentityHash("a", "b-c") {
		t.Fatal("IdentityHash(a-b, c) equals IdentityHash(a, b-c)")
	}
	if IdentityHash("a", "") == IdentityHash("a") {
		t.Fatal("IdentityHash(a, \"\") equals IdentityHash(a)")
	}
	if got := IdentityHash("a"); len(got) != 12 {
		t.Fatalf("IdentityHash length = %d, want 12", len(got))
	}
}

func TestStandardLabelsOwnsOnlyItsOwnTriple(t *testing.T) {
	owner := StandardLabels{Tenant: identityTestTenant, Project: "shop", Environment: "staging-validate"}
	if !owner.Owns(owner.AsMap()) {
		t.Fatal("Owns(its own labels) = false")
	}
	for _, other := range []StandardLabels{
		{Tenant: identityTestTenant, Project: "shop-staging", Environment: "validate"},
		{Tenant: "tn-other", Project: "shop", Environment: "staging-validate"},
		{Tenant: identityTestTenant, Project: "shop", Environment: "production"},
	} {
		if owner.Owns(other.AsMap()) {
			t.Errorf("Owns(labels of %+v) = true", other)
		}
	}
	if owner.Owns(map[string]string{LabelTenant: identityTestTenant}) {
		t.Error("Owns(labels without project and environment) = true")
	}
}
