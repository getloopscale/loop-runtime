// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package celldelivery_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celldelivery"
	"github.com/getloopscale/loop-runtime/operators/internal/scalebounds"
	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

// placementOf runs every root of s under <root>-r<revision>, and serves every workload from
// the instance of serving.
func placementOf(s celldelivery.Snapshot, revision, serving string) celldelivery.Placement {
	p := celldelivery.Placement{Roots: map[string]string{}, Serving: map[string]string{}, Revisions: map[string]int64{}}
	for _, r := range s.Roots {
		p.Roots[r.Name] = r.Name + "-r" + revision
		if r.Unit == loopruntimev1.OwnershipUnitWorkload {
			p.Serving[r.Name] = r.Name + "-r" + serving
			p.Revisions[p.Roots[r.Name]], _ = strconv.ParseInt(revision, 10, 64)
			p.Revisions[p.Serving[r.Name]], _ = strconv.ParseInt(serving, 10, 64)
		}
	}
	return p
}

type gk = schema.GroupKind

var (
	gkService        = gk{Kind: "Service"}
	gkDeployment     = gk{Group: "apps", Kind: "Deployment"}
	gkMiddleware     = gk{Group: "traefik.io", Kind: "Middleware"}
	gkCertificate    = gk{Group: "cert-manager.io", Kind: "Certificate"}
	gkScaledObject   = gk{Group: "keda.sh", Kind: "ScaledObject"}
	gkInterceptor    = gk{Group: "http.keda.sh", Kind: "InterceptorRoute"}
	gkIngressRoute   = gk{Group: "traefik.io", Kind: "IngressRoute"}
	gkExternalSecret = gk{Group: "external-secrets.io", Kind: "ExternalSecret"}
)

// applied indexes rewritten objects by kind and name.
func applied(objs []celldelivery.SnapshotObject) map[gk]map[string]map[string]any {
	out := map[gk]map[string]map[string]any{}
	for _, o := range objs {
		u := unstructured.Unstructured{Object: o.Manifest}
		k := u.GroupVersionKind().GroupKind()
		if out[k] == nil {
			out[k] = map[string]map[string]any{}
		}
		out[k][u.GetName()] = o.Manifest
	}
	return out
}

// Every shared snapshot, rewritten for one revision, names each object the cell names per
// root after its root, keeps the Certificates' names, and leaves no reference to a name the
// cell does not apply: every route leads to a Service, Middleware or TraefikService of the
// revision, every ScaledObject to its own Deployment and InterceptorRoute, every Service and
// PodDisruptionBudget of a workload selects only that instance's pods.
func TestRewriteLeavesNoReferenceToABaseName(t *testing.T) {
	for name, raw := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			s, err := celldelivery.ParseSnapshot(raw)
			if err != nil {
				t.Fatal(err)
			}
			p := placementOf(s, "2", "2")
			objs, err := celldelivery.Rewrite(s, p)
			if err != nil {
				t.Fatalf("Rewrite: %v", err)
			}
			if len(objs) != len(s.Objects) {
				t.Fatalf("Rewrite returned %d objects for %d", len(objs), len(s.Objects))
			}
			got := applied(objs)
			for i, o := range s.Objects {
				before := unstructured.Unstructured{Object: o.Manifest}
				after := unstructured.Unstructured{Object: objs[i].Manifest}
				unit := unitOf(s, o.Root)
				want := celldelivery.InstanceName(before.GetName(), p.Roots[o.Root])
				switch k := before.GroupVersionKind().GroupKind(); {
				case k == gkCertificate || unit == loopruntimev1.OwnershipUnitComponent:
					want = before.GetName()
				case k == gkScaledObject:
					target, _, _ := unstructured.NestedString(o.Manifest, "spec", "scaleTargetRef", "name")
					want = scalebounds.ScaledObjectName(celldelivery.InstanceName(target, p.Roots[o.Root]))
				case k == gkExternalSecret:
					deployment, version, _ := strings.Cut(before.GetName(), "-secrets-")
					want = celldelivery.InstanceName(deployment, p.Roots[o.Root]) + "-secrets-" + version
				}
				if after.GetName() != want {
					t.Errorf("%s %s of root %s is named %s, want %s", before.GetKind(), before.GetName(), o.Root, after.GetName(), want)
				}
				if len(after.GetName()) > 63 && before.GroupVersionKind().GroupKind() != gkExternalSecret {
					t.Errorf("%s %s: %s is not a DNS label", before.GetKind(), before.GetName(), after.GetName())
				}
			}
			checkReferences(t, s, p, got)
		})
	}
}

func unitOf(s celldelivery.Snapshot, root string) loopruntimev1.OwnershipUnit {
	for _, r := range s.Roots {
		if r.Name == root {
			return r.Unit
		}
	}
	return ""
}

func checkReferences(t *testing.T, s celldelivery.Snapshot, p celldelivery.Placement, got map[gk]map[string]map[string]any) {
	t.Helper()
	for name, m := range got[gkIngressRoute] {
		routes, _, _ := unstructured.NestedSlice(m, "spec", "routes")
		for _, r := range routes {
			route := r.(map[string]any)
			services, _, _ := unstructured.NestedSlice(route, "services")
			for _, sv := range services {
				svc := sv.(map[string]any)
				target, kind := svc["name"].(string), svc["kind"]
				if kind == "TraefikService" {
					if !canaryInstance(s, p, target) {
						t.Errorf("IngressRoute %s leads to TraefikService %s, not a canary's instance", name, target)
					}
					continue
				}
				if _, ok := got[gkService][target]; !ok && !celldelivery.PlatformService(target) {
					t.Errorf("IngressRoute %s leads to Service %s, which the revision does not apply", name, target)
				}
			}
			mws, _, _ := unstructured.NestedSlice(route, "middlewares")
			for _, mw := range mws {
				if target := mw.(map[string]any)["name"].(string); got[gkMiddleware][target] == nil {
					t.Errorf("IngressRoute %s uses Middleware %s, which the revision does not apply", name, target)
				}
			}
		}
	}
	for name, m := range got[gkInterceptor] {
		target, _, _ := unstructured.NestedString(m, "spec", "target", "service")
		if got[gkService][target] == nil {
			t.Errorf("InterceptorRoute %s leads to Service %s, which the revision does not apply", name, target)
		}
	}
	for name, m := range got[gkScaledObject] {
		target, _, _ := unstructured.NestedString(m, "spec", "scaleTargetRef", "name")
		if got[gkDeployment][target] == nil || scalebounds.ScaledObjectName(target) != name {
			t.Errorf("ScaledObject %s scales %s, not the canonical one of a Deployment it applies", name, target)
		}
		triggers, _, _ := unstructured.NestedSlice(m, "spec", "triggers")
		for _, tr := range triggers {
			route, ok, _ := unstructured.NestedString(tr.(map[string]any), "metadata", "interceptorRoute")
			if ok && got[gkInterceptor][route] == nil {
				t.Errorf("ScaledObject %s waits on InterceptorRoute %s, which the revision does not apply", name, route)
			}
		}
	}
	for name, m := range got[gkExternalSecret] {
		if target, _, _ := unstructured.NestedString(m, "spec", "target", "name"); target != name {
			t.Errorf("ExternalSecret %s writes Secret %s, not one of its own name", name, target)
		}
	}
	for name, d := range got[gkDeployment] {
		containers, _, _ := unstructured.NestedSlice(d, "spec", "template", "spec", "containers")
		for _, c := range containers {
			sources, _, _ := unstructured.NestedSlice(c.(map[string]any), "envFrom")
			for _, src := range sources {
				secret, _, _ := unstructured.NestedString(src.(map[string]any), "secretRef", "name")
				if strings.Contains(secret, "-secrets-") && (!strings.HasPrefix(secret, name+"-secrets-") || got[gkExternalSecret][secret] == nil) {
					t.Errorf("Deployment %s mounts Secret %s, which no ExternalSecret of its instance writes", name, secret)
				}
			}
		}
		id, _, _ := unstructured.NestedString(d, "spec", "template", "metadata", "labels", celldelivery.InstanceLabel)
		sel, _, _ := unstructured.NestedString(d, "spec", "selector", "matchLabels", celldelivery.InstanceLabel)
		if id == "" || sel != id {
			t.Errorf("Deployment %s: pods of instance %q, selector %q", name, id, sel)
		}
		if svc := got[gkService][name]; svc != nil {
			if v, _, _ := unstructured.NestedString(svc, "spec", "selector", celldelivery.InstanceLabel); v != id {
				t.Errorf("Service %s selects instance %q, its Deployment runs %q", name, v, id)
			}
		}
	}
}

func canaryInstance(s celldelivery.Snapshot, p celldelivery.Placement, name string) bool {
	for _, r := range s.Roots {
		if r.Unit == loopruntimev1.OwnershipUnitCanary && celldelivery.InstanceName(r.Name, p.Roots[r.Name]) == name {
			return true
		}
	}
	return false
}

// Until the promotion, the routes of a revision being prepared lead to the instance that
// serves, the confirmed one, and never to the candidate's.
func TestRoutesLeadToTheServingInstance(t *testing.T) {
	s := readShared(t, "direct-manual")
	p := placementOf(s, "2", "1")
	objs, err := celldelivery.Rewrite(s, p)
	if err != nil {
		t.Fatal(err)
	}
	got := applied(objs)
	servingSvc := celldelivery.InstanceName("shop-api", "shop-api-workload-r1")
	candidateSvc := celldelivery.InstanceName("shop-api", "shop-api-workload-r2")
	if got[gkService][candidateSvc] == nil {
		t.Fatalf("the candidate's Service %s is not applied", candidateSvc)
	}
	routes := 0
	for name, m := range got[gkIngressRoute] {
		rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
		for _, r := range rs {
			svcs, _, _ := unstructured.NestedSlice(r.(map[string]any), "services")
			for _, sv := range svcs {
				routes++
				if target := sv.(map[string]any)["name"]; target != servingSvc {
					t.Errorf("IngressRoute %s leads to %v, want the serving instance's Service %s", name, target, servingSvc)
				}
			}
		}
	}
	if routes == 0 {
		t.Fatal("the snapshot holds no route")
	}
}

func readShared(t *testing.T, name string) celldelivery.Snapshot {
	t.Helper()
	raw, ok := fixtures(t)[name+".json"]
	if !ok {
		raw, ok = fixtures(t)[name]
	}
	if !ok {
		t.Fatalf("no shared snapshot %s", name)
	}
	s, err := celldelivery.ParseSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// edited is s with edit applied to the manifest of kind and name.
func edited(t *testing.T, s celldelivery.Snapshot, kind gk, name string, edit func(m map[string]any)) celldelivery.Snapshot {
	t.Helper()
	out := s
	out.Objects = nil
	found := false
	for _, o := range s.Objects {
		u := unstructured.Unstructured{Object: o.Manifest}
		m := u.DeepCopy().Object
		if u.GroupVersionKind().GroupKind() == kind && u.GetName() == name {
			edit(m)
			found = true
		}
		out.Objects = append(out.Objects, celldelivery.SnapshotObject{Root: o.Root, Manifest: m})
	}
	if !found {
		t.Fatalf("no %s %s in the snapshot", kind.Kind, name)
	}
	return out
}

// A snapshot the closed list of rewrites does not cover is refused whole: applying part of
// it would leave a route, a scaler or a selector on a name no instance holds.
func TestRewriteRefusesWhatItCannotName(t *testing.T) {
	long := strings.Repeat("x", celldelivery.MaxInstanceBaseName+1)
	cases := map[string]func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement){
		"a kind the unit does not hold": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gk{Group: "policy", Kind: "PodDisruptionBudget"}, "shop-api-pdb", func(m map[string]any) {
				m["apiVersion"], m["kind"] = "v1", "ConfigMap"
			})
			return s, placementOf(s, "1", "1")
		},
		"an ExternalSecret not named after its workload's Deployment": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkExternalSecret, "shop-api-secrets-3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60", func(m map[string]any) {
				_ = unstructured.SetNestedField(m, "shop-web-secrets-3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60", "metadata", "name")
				_ = unstructured.SetNestedField(m, "shop-web-secrets-3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60", "spec", "target", "name")
			})
			return s, placementOf(s, "1", "1")
		},
		"an ExternalSecret that writes a Secret of another name": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkExternalSecret, "shop-api-secrets-3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60", func(m map[string]any) {
				_ = unstructured.SetNestedField(m, "app-env", "spec", "target", "name")
			})
			return s, placementOf(s, "1", "1")
		},
		"a Deployment that mounts the Secret of another workload": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "canary-mixed")
			s = edited(t, s, gkDeployment, "shop-web", func(m map[string]any) {
				cs, _, _ := unstructured.NestedSlice(m, "spec", "template", "spec", "containers")
				cs[0].(map[string]any)["envFrom"] = []any{map[string]any{"secretRef": map[string]any{"name": "shop-jobs-secrets-3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60"}}}
				_ = unstructured.SetNestedSlice(m, cs, "spec", "template", "spec", "containers")
			})
			return s, placementOf(s, "1", "1")
		},
		"a route to a Service the snapshot does not hold": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkIngressRoute, "shop-api", func(m map[string]any) {
				rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
				rs[0].(map[string]any)["services"] = []any{map[string]any{"name": "elsewhere", "port": int64(80)}}
				_ = unstructured.SetNestedSlice(m, rs, "spec", "routes")
			})
			return s, placementOf(s, "1", "1")
		},
		"a route through a Middleware the snapshot does not hold": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkIngressRoute, "shop-api", func(m map[string]any) {
				rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
				rs[0].(map[string]any)["middlewares"] = []any{map[string]any{"name": "elsewhere"}}
				_ = unstructured.SetNestedSlice(m, rs, "spec", "routes")
			})
			return s, placementOf(s, "1", "1")
		},
		"a route to a TraefikService of no canary": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkIngressRoute, "shop-api", func(m map[string]any) {
				rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
				rs[0].(map[string]any)["services"] = []any{map[string]any{"kind": "TraefikService", "name": "shop-api-workload"}}
				_ = unstructured.SetNestedSlice(m, rs, "spec", "routes")
			})
			return s, placementOf(s, "1", "1")
		},
		"a base name an instance name would make too long": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkMiddleware, "shop-api-body-limit", func(m map[string]any) {
				_ = unstructured.SetNestedField(m, long, "metadata", "name")
			})
			return s, placementOf(s, "1", "1")
		},
		"a ScaledObject whose instance name is not a DNS label": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-autoscaled")
			base := strings.Repeat("d", celldelivery.MaxInstanceBaseName)
			s = edited(t, s, gkDeployment, "shop-api", func(m map[string]any) { _ = unstructured.SetNestedField(m, base, "metadata", "name") })
			s = edited(t, s, gkScaledObject, "shop-api-scaledobject", func(m map[string]any) {
				_ = unstructured.SetNestedField(m, base, "spec", "scaleTargetRef", "name")
			})
			// The pinned secrets follow the Deployment, so the ScaledObject's name is the only
			// one the cell cannot give.
			for _, version := range []string{"3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60", "c4d5e6f7-0a1b-4c2d-9e3f-4a5b6c7d8e9f"} {
				pinned := base + "-secrets-" + version
				s = edited(t, s, gkExternalSecret, "shop-api-secrets-"+version, func(m map[string]any) {
					_ = unstructured.SetNestedField(m, pinned, "metadata", "name")
					_ = unstructured.SetNestedField(m, pinned, "spec", "target", "name")
				})
			}
			return s, placementOf(s, "1", "1")
		},
		"a ScaledObject of a Deployment of another workload": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-autoscaled")
			s = edited(t, s, gkScaledObject, "shop-api-scaledobject", func(m map[string]any) {
				_ = unstructured.SetNestedField(m, "elsewhere", "spec", "scaleTargetRef", "name")
			})
			return s, placementOf(s, "1", "1")
		},
		"a scaler that waits on an InterceptorRoute the snapshot does not hold": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-scale-to-zero")
			s = edited(t, s, gkScaledObject, "shop-api-scaledobject", func(m map[string]any) {
				ts, _, _ := unstructured.NestedSlice(m, "spec", "triggers")
				for _, tr := range ts {
					if md, ok := tr.(map[string]any)["metadata"].(map[string]any); ok {
						if _, ok := md["interceptorRoute"]; ok {
							md["interceptorRoute"] = "elsewhere"
						}
					}
				}
				_ = unstructured.SetNestedSlice(m, ts, "spec", "triggers")
			})
			return s, placementOf(s, "1", "1")
		},
		"an InterceptorRoute to a Service the snapshot does not hold": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-scale-to-zero")
			s = edited(t, s, gkInterceptor, "shop-api", func(m map[string]any) {
				_ = unstructured.SetNestedField(m, "elsewhere", "spec", "target", "service")
			})
			return s, placementOf(s, "1", "1")
		},
		"a route to a Service that is neither in the snapshot nor the platform's": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkIngressRoute, "shop-api", func(m map[string]any) { routeTo(m, "Service", cellapi.PausedServiceName+"x") })
			return s, placementOf(s, "1", "1")
		},
		"a route to a TraefikService under a platform Service's name": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkIngressRoute, "shop-api", func(m map[string]any) { routeTo(m, "TraefikService", cellapi.PausedServiceName) })
			return s, placementOf(s, "1", "1")
		},
		"a workload with no serving instance": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			p := placementOf(s, "1", "1")
			p.Serving = map[string]string{}
			return s, p
		},
		"a root with no root of the record": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			p := placementOf(s, "1", "1")
			delete(p.Roots, "shop-api-routes")
			return s, p
		},
		"a Deployment without selector labels": func(t *testing.T) (celldelivery.Snapshot, celldelivery.Placement) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkDeployment, "shop-api", func(m map[string]any) {
				unstructured.RemoveNestedField(m, "spec", "selector", "matchLabels")
			})
			return s, placementOf(s, "1", "1")
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			s, p := build(t)
			if _, err := celldelivery.Rewrite(s, p); !errors.Is(err, celldelivery.ErrSnapshotInvalid) {
				t.Fatalf("Rewrite: %v, want %v", err, celldelivery.ErrSnapshotInvalid)
			}
		})
	}
}

// The name of an instance depends only on its root: a revision that keeps a root keeps its
// objects' names, and two roots never share one.
// routeTo makes every route of an IngressRoute lead to the one service of kind and name given.
func routeTo(m map[string]any, kind, name string) {
	rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
	for i := range rs {
		rs[i].(map[string]any)["services"] = []any{map[string]any{"kind": kind, "name": name, "port": int64(cellapi.PausedServicePort)}}
	}
	_ = unstructured.SetNestedSlice(m, rs, "spec", "routes")
}

// A route reaches each platform Service the cell keeps in the namespace (the paused responder's
// and the interceptor's) under the Service's own name, which no snapshot holds: the cell's
// admission takes those ExternalName Services under no other name.
func TestARouteReachesAPlatformServiceByItsName(t *testing.T) {
	for _, platform := range []string{cellapi.PausedServiceName, cellapi.InterceptorServiceName} {
		t.Run(platform, func(t *testing.T) {
			s := readShared(t, "direct-manual")
			s = edited(t, s, gkIngressRoute, "shop-api", func(m map[string]any) { routeTo(m, "Service", platform) })
			objs, err := celldelivery.Rewrite(s, placementOf(s, "1", "1"))
			if err != nil {
				t.Fatalf("Rewrite: %v", err)
			}
			// The edited route is the one that names no instance; the custom domain's route
			// still leads to the workload.
			routes := 0
			for _, m := range applied(objs)[gkIngressRoute] {
				rs, _, _ := unstructured.NestedSlice(m, "spec", "routes")
				for _, r := range rs {
					services, _, _ := unstructured.NestedSlice(r.(map[string]any), "services")
					for _, sv := range services {
						if sv.(map[string]any)["name"] == platform {
							routes++
						}
					}
				}
			}
			if routes == 0 {
				t.Fatalf("no route of the revision leads to %s once rewritten", platform)
			}
		})
	}
}

func TestInstanceNamesFollowTheRoot(t *testing.T) {
	if a, b := celldelivery.InstanceName("web", "web-workload-r1"), celldelivery.InstanceName("web", "web-workload-r1"); a != b {
		t.Fatalf("one root, two names: %s and %s", a, b)
	}
	if a, b := celldelivery.InstanceName("web", "web-workload-r1"), celldelivery.InstanceName("web", "web-workload-r2"); a == b {
		t.Fatalf("two roots share the name %s", a)
	}
	if got := celldelivery.InstanceName("web", "web-workload-r1"); len(got) != len("web")+9 {
		t.Fatalf("instance name %s: want the base name and 9 characters", got)
	}
}

// A component root's objects keep their names, its ScaledObject included: the cell names
// per root only what a unit of the renderer holds, and a component root scales a Deployment
// that keeps its name.
func TestAComponentRootKeepsItsScaledObjectsName(t *testing.T) {
	deployment := map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"namespace": "ns", "name": "api-0123abcd"},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "api-0123abcd"}},
			"template": map[string]any{"metadata": map[string]any{"labels": map[string]any{"app": "api-0123abcd"}}},
		},
	}
	scaler := map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
		"metadata": map[string]any{"namespace": "ns", "name": scalebounds.ScaledObjectName("api-0123abcd")},
		"spec":     map[string]any{"scaleTargetRef": map[string]any{"name": "api-0123abcd"}},
	}
	s := celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots:         []celldelivery.SnapshotRoot{{Name: "api", Unit: loopruntimev1.OwnershipUnitComponent, Content: "0123abcd", RefersTo: []string{}}},
		Objects:       []celldelivery.SnapshotObject{{Root: "api", Manifest: deployment}, {Root: "api", Manifest: scaler}},
	}
	objs, err := celldelivery.Rewrite(s, placementOf(s, "1", "1"))
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	got := applied(objs)
	if _, ok := got[gkDeployment]["api-0123abcd"]; !ok {
		t.Errorf("the Deployment was renamed: %v", got[gkDeployment])
	}
	name := scalebounds.ScaledObjectName("api-0123abcd")
	so, ok := got[gkScaledObject][name]
	if !ok {
		t.Fatalf("the ScaledObject is not named %s: %v", name, got[gkScaledObject])
	}
	if target, _, _ := unstructured.NestedString(so, "spec", "scaleTargetRef", "name"); target != "api-0123abcd" {
		t.Errorf("the ScaledObject scales %q, want api-0123abcd", target)
	}
}

// The ExternalSecret of a pinned version, and the Secret it writes, are DNS subdomains: their
// instance name may pass a DNS label, as the version's UUID alone takes 36 characters.
func TestAPinnedSecretsInstanceNameIsASubdomain(t *testing.T) {
	deployment := strings.Repeat("d", celldelivery.MaxInstanceBaseName)
	secret := deployment + "-secrets-3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60"
	s := celldelivery.Snapshot{
		SchemaVersion: celldelivery.SnapshotSchemaVersion,
		Roots:         []celldelivery.SnapshotRoot{{Name: "w", Unit: loopruntimev1.OwnershipUnitWorkload, Content: "c", RefersTo: []string{}}},
		Objects: []celldelivery.SnapshotObject{
			{Root: "w", Manifest: map[string]any{
				"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"namespace": "ns", "name": deployment},
				"spec": map[string]any{
					"selector": map[string]any{"matchLabels": map[string]any{"app": deployment}},
					"template": map[string]any{
						"metadata": map[string]any{"labels": map[string]any{"app": deployment}},
						"spec": map[string]any{"containers": []any{map[string]any{
							"name": "app", "envFrom": []any{map[string]any{"secretRef": map[string]any{"name": secret}}},
						}}},
					},
				},
			}},
			{Root: "w", Manifest: map[string]any{
				"apiVersion": "external-secrets.io/v1", "kind": "ExternalSecret", "metadata": map[string]any{"namespace": "ns", "name": secret},
				"spec": map[string]any{"target": map[string]any{"name": secret, "creationPolicy": "Owner"}},
			}},
		},
	}
	p := placementOf(s, "1", "1")
	objs, err := celldelivery.Rewrite(s, p)
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	want := celldelivery.InstanceName(deployment, p.Roots["w"]) + "-secrets-3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60"
	if _, ok := applied(objs)[gkExternalSecret][want]; !ok || len(want) <= 63 {
		t.Fatalf("the ExternalSecret is not applied as %s (%d characters): %v", want, len(want), applied(objs)[gkExternalSecret])
	}
}

// A snapshot holds no platform Service: the cell keeps the paused responder's and the
// interceptor's in every namespace, and a route reaches them by name, so a Service of the
// snapshot under one of those names would take their place.
func TestASnapshotThatHoldsAPlatformServiceIsRefused(t *testing.T) {
	for _, platform := range []string{cellapi.PausedServiceName, cellapi.InterceptorServiceName} {
		t.Run(platform, func(t *testing.T) {
			s := readShared(t, "direct-manual")
			routes := ""
			for _, r := range s.Roots {
				if r.Unit == loopruntimev1.OwnershipUnitRoutes {
					routes = r.Name
				}
			}
			if routes == "" {
				t.Fatal("direct-manual has no routes root")
			}
			s.Objects = append(s.Objects, celldelivery.SnapshotObject{Root: routes, Manifest: map[string]any{
				"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": platform},
				"spec": map[string]any{"type": "ExternalName", "externalName": "elsewhere.example"},
			}})
			_, err := celldelivery.Rewrite(s, placementOf(s, "1", "1"))
			if !errors.Is(err, celldelivery.ErrSnapshotInvalid) || !strings.Contains(err.Error(), "the cell keeps the platform Services") {
				t.Fatalf("Rewrite of a snapshot that holds Service %s: %v, want it refused as a platform Service", platform, err)
			}
		})
	}
}

// A revision rendered before the Certificates moved to the component root hangs a custom
// domain's Certificate from the domain root and the app's from its routes root. A rollback to
// such a revision still reaches the cell, and rewriting it must keep each Certificate's name,
// or the issuer would issue it again.
func TestRewriteKeepsTheNameOfACertificateOnARoutesOrDomainRoot(t *testing.T) {
	s, err := celldelivery.ParseSnapshot(fixtures(t)["direct-manual.json"])
	if err != nil {
		t.Fatal(err)
	}
	moved := map[string]string{"tls-cd-api-example-org": "cd-api-example-org", "tls-shop-api": "shop-api-routes"}
	found := 0
	for i, o := range s.Objects {
		name := (&unstructured.Unstructured{Object: o.Manifest}).GetName()
		if root, ok := moved[name]; ok {
			s.Objects[i].Root = root
			found++
		}
	}
	if found != len(moved) {
		t.Fatalf("the fixture holds %d of the Certificates %v", found, moved)
	}
	objs, err := celldelivery.Rewrite(s, placementOf(s, "2", "2"))
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	for i, o := range s.Objects {
		before := unstructured.Unstructured{Object: o.Manifest}
		if before.GroupVersionKind().GroupKind() != gkCertificate {
			continue
		}
		if got := (&unstructured.Unstructured{Object: objs[i].Manifest}).GetName(); got != before.GetName() {
			t.Errorf("Certificate %s of root %s is named %s, want its own name", before.GetName(), o.Root, got)
		}
	}
}
