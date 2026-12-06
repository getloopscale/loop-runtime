// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package seed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// loop-console in production mode refuses to start when it is given a service's address
// without that service's platform-admin key. So for the services staging deploys under
// their own names the seed keeps the address in the same Secret as the key: the console
// gets both or neither. The Secret names are the ones charts/loop-console/values-bootstrap.yaml
// mounts; the variable names are the ones loop-console's internal/config/config.go reads.
var addressedServices = map[string]struct{ secret, urlEnv, url string }{
	"loopguardrails": {"loopguardrails-platform-admin", "TRUST_BASE_URL", "http://loopguardrails.loop-runtime-data-plane.svc.cluster.local:8080"},
	"loopprompt":     {"loopprompt-platform-admin", "PROMPTLY_BASE_URL", "http://loopprompt.loop-runtime-data-plane.svc.cluster.local:3000"},
	"loopmem":        {"loopmem-platform-admin", "LOOPMEM_BASE_URL", "http://loopmem.loop-runtime-data-plane.svc.cluster.local:8080"},
	"looprag":        {"looprag-platform-admin", "RAG_BASE_URL", "http://looprag.loop-runtime-data-plane.svc.cluster.local:8787"},
	"looptrace":      {"looptrace-platform-admin", "LENS_BASE_URL", "http://looptrace.loop-runtime-data-plane.svc.cluster.local:4318"},
}

func addressedServiceNames() []string {
	names := make([]string, 0, len(addressedServices))
	for name := range addressedServices {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (f *dataPlaneFixture) storedData(service string) map[string][]byte {
	f.t.Helper()
	var s corev1.Secret
	if err := f.client.Get(context.Background(), fakeKey("loop-runtime-system", addressedServices[service].secret), &s); err != nil {
		return nil
	}
	return s.Data
}

func TestDataPlaneAdminKeysStoresTheServiceAddressBesideItsKey(t *testing.T) {
	f := newDataPlaneFixture(t, addressedServiceNames())

	got := NewDataPlaneAdminKeysSeed().Run(f.deps())

	if got.Verdict != PASS {
		t.Fatalf("Verdict = %s (%s), want PASS", got.Verdict, got.Reason)
	}
	for svc, want := range addressedServices {
		if key := f.storedKey(svc); !f.admins[svc].valid[key] {
			t.Errorf("%s: stored key %q is not one the service minted", svc, key)
		}
		if url := string(f.storedData(svc)[want.urlEnv]); url != want.url {
			t.Errorf("%s: %s = %q, want %q", svc, want.urlEnv, url, want.url)
		}
	}
}

func TestDataPlaneAdminKeysRecordsTheAddressOfAKeyItKeeps(t *testing.T) {
	// A key stored before the address was: it still authenticates, so it is kept, and the
	// Secret gains the address the console needs to use it.
	f := newDataPlaneFixture(t, []string{"loopguardrails"}, storedAdminKeySecret(t, "loopguardrails", "trust-still-good"))
	f.admins["loopguardrails"].valid["trust-still-good"] = true

	got := NewDataPlaneAdminKeysSeed().Run(f.deps())

	if got.Verdict != PASS {
		t.Fatalf("Verdict = %s (%s), want PASS", got.Verdict, got.Reason)
	}
	if n := f.admins["loopguardrails"].mintCount(); n != 0 {
		t.Errorf("minted %d key(s) although the stored one authenticates", n)
	}
	data := f.storedData("loopguardrails")
	if k := string(data["TRUST_PLATFORM_ADMIN_KEY"]); k != "trust-still-good" {
		t.Errorf("stored key replaced with %q", k)
	}
	if url := string(data["TRUST_BASE_URL"]); url != addressedServices["loopguardrails"].url {
		t.Errorf("TRUST_BASE_URL = %q, want %q", url, addressedServices["loopguardrails"].url)
	}
}

func TestDataPlaneAdminKeysStoresNoAddressWithoutAKey(t *testing.T) {
	// The bootstrap is spent and no key works: an address alone would stop loop-console
	// from starting, so nothing is written.
	f := newDataPlaneFixture(t, []string{"loopprompt"})
	f.admins["loopprompt"].refuseMint = true

	got := NewDataPlaneAdminKeysSeed().Run(f.deps())

	if got.Verdict != FAIL {
		t.Fatalf("Verdict = %s (%s), want FAIL", got.Verdict, got.Reason)
	}
	if data := f.storedData("loopprompt"); data != nil {
		t.Errorf("a Secret was written without a key: keys %v", keysOf(data))
	}
}

func TestDataPlaneEdgeLeavesAloneTheServicesTheEdgeDoesNotServe(t *testing.T) {
	// loopguardrails and loopprompt are reached by loop-console from inside the cluster;
	// the public edge serves neither, so there is no route to probe.
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		forwardAuthDenial(w)
	}))
	defer srv.Close()

	got := NewDataPlaneEdgeSeed().Run(edgeDeps(t, srv, "loopguardrails", "loopprompt"))

	if got.Verdict != SKIP {
		t.Errorf("Verdict = %s (%s), want SKIP", got.Verdict, got.Reason)
	}
	if len(paths) != 0 {
		t.Errorf("probed %v on the edge, which serves neither service", paths)
	}
}

func TestDataPlaneAdminKeysGivesLoopmemItsKeyUnderBothConsoleNames(t *testing.T) {
	// loop-console uses LOOPMEM_PLATFORM_ADMIN_KEY, but in production mode it refuses to
	// start with LOOPMEM_BASE_URL and no LOOPMEM_API_KEY. The same key goes under both.
	f := newDataPlaneFixture(t, []string{"loopmem"})

	got := NewDataPlaneAdminKeysSeed().Run(f.deps())

	if got.Verdict != PASS {
		t.Fatalf("Verdict = %s (%s), want PASS", got.Verdict, got.Reason)
	}
	data := f.storedData("loopmem")
	key := string(data["LOOPMEM_PLATFORM_ADMIN_KEY"])
	if !f.admins["loopmem"].valid[key] {
		t.Fatalf("LOOPMEM_PLATFORM_ADMIN_KEY %q is not a key loopmem minted", key)
	}
	if legacy := string(data["LOOPMEM_API_KEY"]); legacy != key {
		t.Errorf("LOOPMEM_API_KEY = %q, want the platform-admin key %q", legacy, key)
	}
}

func TestDataPlaneAdminKeysAddsTheLegacyNameToALoopmemKeyItKeeps(t *testing.T) {
	stored := storedAdminKeySecret(t, "loopmem", "mem-still-good")
	f := newDataPlaneFixture(t, []string{"loopmem"}, stored)
	f.admins["loopmem"].valid["mem-still-good"] = true

	got := NewDataPlaneAdminKeysSeed().Run(f.deps())

	if got.Verdict != PASS {
		t.Fatalf("Verdict = %s (%s), want PASS", got.Verdict, got.Reason)
	}
	if n := f.admins["loopmem"].mintCount(); n != 0 {
		t.Errorf("minted %d key(s) although the stored one authenticates", n)
	}
	if legacy := string(f.storedData("loopmem")["LOOPMEM_API_KEY"]); legacy != "mem-still-good" {
		t.Errorf("LOOPMEM_API_KEY = %q, want the kept key", legacy)
	}
}

func keysOf(data map[string][]byte) []string {
	out := make([]string, 0, len(data))
	for k := range data {
		out = append(out, k)
	}
	return out
}
