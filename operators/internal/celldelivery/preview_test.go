// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
)

var previewOpts = celldelivery.PreviewOptions{RouterNamespace: "traefik", TLSOption: "preview"}

// stableRoutes are the IngressRoutes of s's routes and domain units, as Rewrite applies them
// under p, by name.
func stableRoutes(t *testing.T, s celldelivery.Snapshot, p celldelivery.Placement) map[string]map[string]any {
	t.Helper()
	objs, err := celldelivery.Rewrite(s, p)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, o := range objs {
		u := unstructured.Unstructured{Object: o.Manifest}
		unit := unitOf(s, o.Root)
		if u.GroupVersionKind().GroupKind() == gkIngressRoute && (unit == loopruntimev1.OwnershipUnitRoutes || unit == loopruntimev1.OwnershipUnitDomain) {
			out[u.GetName()] = o.Manifest
		}
	}
	return out
}

func matches(t *testing.T, m map[string]any) []string {
	t.Helper()
	rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
	var out []string
	for _, r := range rs {
		out = append(out, r.(map[string]any)["match"].(string))
	}
	return out
}

func services(t *testing.T, m map[string]any) []string {
	t.Helper()
	rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
	var out []string
	for _, r := range rs {
		svcs, _, _ := unstructured.NestedSlice(r.(map[string]any), "services")
		for _, sv := range svcs {
			out = append(out, sv.(map[string]any)["name"].(string))
		}
	}
	return out
}

// A candidate server whose instance is not the serving one gets a twin of each stable route of
// its routes and its domain units: on the preview entry point alone, under the workload's
// root, leading to the candidate's own Service, matching the stable route's host and the
// candidate's instance header, and naming the preview TLSOption.
func TestACandidateServerGetsATwinOfEachStableRoute(t *testing.T) {
	s := readShared(t, "direct-manual")
	p := placementOf(s, "2", "1")
	twins, err := celldelivery.PreviewTwins(s, p, previewOpts)
	if err != nil {
		t.Fatal(err)
	}
	candidate := "shop-api-workload-r2"
	id := celldelivery.InstanceID(candidate)
	candidateSvc := celldelivery.InstanceName("shop-api", candidate)
	stable := stableRoutes(t, s, p)
	if len(stable) < 2 {
		t.Fatalf("the snapshot holds %d stable routes, want the routes unit's and the domain unit's", len(stable))
	}
	domain := false
	for _, o := range s.Objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		if unitOf(s, o.Root) == loopruntimev1.OwnershipUnitDomain && u.GroupVersionKind().GroupKind() == gkIngressRoute {
			domain = true
		}
	}
	if !domain {
		t.Fatal("the snapshot holds no IngressRoute of a domain unit")
	}
	got := map[string]celldelivery.SnapshotObject{}
	for _, tw := range twins {
		got[(&unstructured.Unstructured{Object: tw.Manifest}).GetName()] = tw
	}
	if len(got) != len(stable) {
		t.Fatalf("%d twins %v, want one for each of the %d stable routes", len(got), keys(got), len(stable))
	}
	for name, route := range stable {
		twinName := celldelivery.PreviewRouteName(name, id)
		tw, ok := got[twinName]
		if !ok {
			t.Fatalf("no twin %s of stable route %s among %v", twinName, name, keys(got))
		}
		if tw.Root != "shop-api-workload" {
			t.Errorf("twin %s hangs from root %s, want the workload's, shop-api-workload", twinName, tw.Root)
		}
		eps, _, _ := unstructured.NestedStringSlice(tw.Manifest, "spec", "entryPoints")
		if !slices.Equal(eps, []string{celldelivery.PreviewEntryPoint}) {
			t.Errorf("twin %s is on entry points %v, want [%s]", twinName, eps, celldelivery.PreviewEntryPoint)
		}
		want := matches(t, route)
		for i, m := range matches(t, tw.Manifest) {
			if m != want[i]+" && Header(`"+celldelivery.InstanceHeader+"`, `"+id+"`)" {
				t.Errorf("twin %s route %d matches %q, want %q with the candidate's instance header", twinName, i, m, want[i])
			}
		}
		for _, svc := range services(t, tw.Manifest) {
			if svc != candidateSvc {
				t.Errorf("twin %s leads to Service %s, want the candidate's, %s", twinName, svc, candidateSvc)
			}
		}
		opts, _, _ := unstructured.NestedStringMap(tw.Manifest, "spec", "tls", "options")
		if opts["name"] != "preview" || opts["namespace"] != "traefik" {
			t.Errorf("twin %s names TLSOption %v, want traefik/preview", twinName, opts)
		}
		if mw := middlewares(tw.Manifest); !anyHasSuffix(mw, "-"+id) {
			t.Errorf("twin %s names Middlewares %v, want the candidate instance's revision Middleware", twinName, mw)
		}
	}
	// The stable routes themselves still lead to the serving instance.
	for name, route := range stable {
		for _, svc := range services(t, route) {
			if svc == candidateSvc {
				t.Errorf("stable route %s leads to the candidate's Service %s, want the serving instance's", name, svc)
			}
		}
	}
}

func middlewares(m map[string]any) []string {
	rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
	var out []string
	for _, r := range rs {
		mws, _, _ := unstructured.NestedSlice(r.(map[string]any), "middlewares")
		for _, mw := range mws {
			out = append(out, mw.(map[string]any)["name"].(string))
		}
	}
	return out
}

func anyHasSuffix(names []string, suffix string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return strings.HasSuffix(n, suffix) })
}

func keys(m map[string]celldelivery.SnapshotObject) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// A workload whose instance is the serving one gets no twin: on a first deploy the stable route
// leads to the candidate and proves it, and a revision that keeps the confirmed workload root
// is proven through the stable route as it always was.
func TestAServingInstanceGetsNoTwin(t *testing.T) {
	s := readShared(t, "direct-manual")
	for _, p := range []celldelivery.Placement{placementOf(s, "2", "2"), placementOf(s, "1", "1")} {
		twins, err := celldelivery.PreviewTwins(s, p, previewOpts)
		if err != nil || len(twins) != 0 {
			t.Fatalf("serving %v: twins %d, %v; want none", p.Serving, len(twins), err)
		}
	}
}

// A server that scales to zero, a progressive server and a worker get no twin: the interceptor,
// the canary's analysis and no route prove them.
func TestOnlyADirectServerWithAFloorGetsATwin(t *testing.T) {
	for _, name := range []string{"direct-scale-to-zero", "canary-manual", "worker-autoscaled"} {
		s := readShared(t, name)
		twins, err := celldelivery.PreviewTwins(s, placementOf(s, "2", "1"), previewOpts)
		if err != nil || len(twins) != 0 {
			t.Errorf("%s: twins %d, %v; want none", name, len(twins), err)
		}
	}
	// The server of a mixed snapshot gets its twins, and the worker none.
	s := readShared(t, "cell-level-mixed")
	twins, err := celldelivery.PreviewTwins(s, placementOf(s, "2", "1"), previewOpts)
	if err != nil || len(twins) == 0 {
		t.Fatalf("cell-level-mixed: twins %d, %v; want the server's", len(twins), err)
	}
	for _, tw := range twins {
		if tw.Root != "shop-api-workload" {
			t.Errorf("twin under root %s, want the server's only", tw.Root)
		}
	}
}

// A stable route the twin cannot follow is refused, not twinned on a guess: one off the public
// entry points, and one whose match is more than one host.
func TestAStableRouteTheTwinCannotFollowIsRefused(t *testing.T) {
	base := readShared(t, "direct-manual")
	var route string
	for _, o := range base.Objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		if unitOf(base, o.Root) == loopruntimev1.OwnershipUnitRoutes && u.GroupVersionKind().GroupKind() == gkIngressRoute {
			route = u.GetName()
		}
	}
	for what, edit := range map[string]func(m map[string]any){
		"on preview": func(m map[string]any) {
			_ = unstructured.SetNestedStringSlice(m, []string{"preview"}, "spec", "entryPoints")
		},
		"with no entry point": func(m map[string]any) {
			unstructured.RemoveNestedField(m, "spec", "entryPoints")
		},
		"matching two hosts": func(m map[string]any) {
			rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
			r := rs[0].(map[string]any)
			r["match"] = r["match"].(string) + " || Host(`other.example.org`)"
			_ = unstructured.SetNestedSlice(m, rs, "spec", "routes")
		},
	} {
		s := edited(t, base, gkIngressRoute, route, edit)
		if _, err := celldelivery.PreviewTwins(s, placementOf(s, "2", "1"), previewOpts); !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
			t.Errorf("a stable route %s: %v, want ErrSnapshotInvalid", what, err)
		}
	}
}

// A twin needs the routers' namespace and TLSOption: without them it would name a TLSOption
// no router has, and the prober's handshake would never succeed.
func TestATwinNeedsTheRoutersSettings(t *testing.T) {
	s := readShared(t, "direct-manual")
	for _, opts := range []celldelivery.PreviewOptions{{}, {RouterNamespace: "traefik"}, {TLSOption: "preview"}} {
		if _, err := celldelivery.PreviewTwins(s, placementOf(s, "2", "1"), opts); err == nil {
			t.Errorf("options %+v: no error, want one", opts)
		}
	}
}

// A twin's name is a DNS label for any stable name, the stable name and the instance in it
// when they fit, and two long stable names with one prefix keep two names.
func TestPreviewRouteNameIsABoundedLabel(t *testing.T) {
	if got := celldelivery.PreviewRouteName("shop-api", "0a1b2c3d"); got != "shop-api-p-0a1b2c3d" {
		t.Fatalf("PreviewRouteName(shop-api) = %s, want shop-api-p-0a1b2c3d", got)
	}
	long := strings.Repeat("a", 60)
	a, b := celldelivery.PreviewRouteName(long+"-x", "0a1b2c3d"), celldelivery.PreviewRouteName(long+"-y", "0a1b2c3d")
	for _, n := range []string{a, b} {
		if len(n) > 63 || !strings.HasSuffix(n, "-p-0a1b2c3d") {
			t.Fatalf("PreviewRouteName of a long name = %s (%d), want at most 63 ending in -p-0a1b2c3d", n, len(n))
		}
	}
	if a == b {
		t.Fatalf("two long stable names share twin name %s", a)
	}
}

// Only a route on the preview entry point alone is a twin: the stable routes' readers keep
// every other.
func TestIsPreviewIsExactlyThePreviewEntryPoint(t *testing.T) {
	for _, c := range []struct {
		eps  []string
		want bool
	}{
		{[]string{"preview"}, true},
		{[]string{"preview", "websecure"}, false},
		{[]string{"websecure"}, false},
		{nil, false},
	} {
		if got := celldelivery.IsPreview(c.eps); got != c.want {
			t.Errorf("IsPreview(%v) = %v, want %v", c.eps, got, c.want)
		}
	}
}
