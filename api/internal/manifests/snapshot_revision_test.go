// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"encoding/json"
	"reflect"
	"testing"
)

// snapshotOf renders the modality of the cell delivery fixtures named, an app at zero included.
func snapshotOf(t *testing.T, modality string) snapshot {
	t.Helper()
	raw, err := renderSnapshot(snapshotInputs()[modality])
	if err != nil {
		t.Fatal(err)
	}
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// routeMiddlewares are the names of the Middlewares of each route of the IngressRoute of the
// snapshot's object named, by the IngressRoute's name.
func routeMiddlewares(s snapshot) map[string][][]string {
	out := map[string][][]string{}
	for _, o := range s.Objects {
		if o.Manifest["kind"] != "IngressRoute" {
			continue
		}
		name := objectName(o.Manifest)
		for _, r := range ingressRoutes(o.Manifest) {
			var names []string
			list, _ := r["middlewares"].([]any)
			for _, mw := range list {
				names = append(names, mw.(map[string]any)["name"].(string))
			}
			out[name] = append(out[name], names)
		}
	}
	return out
}

// A server's stable routes, its default one and each custom domain's, end with the server's
// revision Middleware, which hangs from its workload and writes only the revision header, with
// no value: the cell gives it the value of the instance the route leads to.
func TestStableRoutesEndWithTheWorkloadsRevisionMiddleware(t *testing.T) {
	for _, modality := range []string{"direct-manual", "direct-autoscaled", "canary-manual"} {
		t.Run(modality, func(t *testing.T) {
			s := snapshotOf(t, modality)
			var held []snapshotObject
			for _, o := range s.Objects {
				if o.Manifest["kind"] == "Middleware" && objectName(o.Manifest) == "shop-api-revision" {
					held = append(held, o)
				}
			}
			if len(held) != 1 || held[0].Root != "shop-api-workload" {
				t.Fatalf("revision Middlewares %+v, want one in shop-api-workload", held)
			}
			want := map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]any{RevisionHeader: ""}}}
			if got := held[0].Manifest["spec"]; !reflect.DeepEqual(got, want) {
				t.Fatalf("the revision Middleware's spec is %v, want %v", got, want)
			}
			routes := routeMiddlewares(s)
			for _, stable := range []string{"shop-api", "cd-api-example-org"} {
				for i, mws := range routes[stable] {
					if len(mws) == 0 || mws[len(mws)-1] != "shop-api-revision" {
						t.Fatalf("route %d of %s has Middlewares %v, want them to end with shop-api-revision", i, stable, mws)
					}
				}
				if len(routes[stable]) == 0 {
					t.Fatalf("no stable route %s in %v", stable, routes)
				}
			}
			// A weighted route splits the requests between two instances: no revision header.
			for _, weighted := range []string{"shop-api-canary", "cd-api-example-org-canary"} {
				for i, mws := range routes[weighted] {
					for _, mw := range mws {
						if mw == "shop-api-revision" {
							t.Fatalf("weighted route %s route %d uses the revision Middleware", weighted, i)
						}
					}
				}
			}
		})
	}
}

// A server that scales to zero and a worker get no revision Middleware: the first's routes lead
// to the interceptor (#1711), the second has none.
func TestNoRevisionMiddlewareWithoutARouteToTheWorkload(t *testing.T) {
	for _, modality := range []string{"direct-scale-to-zero", "worker-autoscaled"} {
		t.Run(modality, func(t *testing.T) {
			for _, o := range snapshotOf(t, modality).Objects {
				if o.Manifest["kind"] == "Middleware" && objectName(o.Manifest) == "shop-api-revision" {
					t.Fatalf("%s renders a revision Middleware in %s", modality, o.Root)
				}
			}
		})
	}
}
