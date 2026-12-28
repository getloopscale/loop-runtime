// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// fullRoot is a snapshot root with every field the renderer may write.
type fullRoot struct {
	Name         string   `json:"name"`
	Unit         string   `json:"unit"`
	Content      string   `json:"content"`
	RefersTo     []string `json:"refersTo"`
	Role         string   `json:"role"`
	MinReplicas  *int64   `json:"minReplicas"`
	Delivery     string   `json:"delivery"`
	DirectReason string   `json:"directReason"`
	Steps        []int64  `json:"steps"`
}

type fullSnapshot struct {
	Roots   []fullRoot `json:"roots"`
	Objects []struct {
		Root     string         `json:"root"`
		Manifest map[string]any `json:"manifest"`
	} `json:"objects"`
}

func decodeFull(t *testing.T, raw []byte) fullSnapshot {
	t.Helper()
	var s fullSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode the snapshot: %v", err)
	}
	return s
}

func (s fullSnapshot) root(t *testing.T, name string) fullRoot {
	t.Helper()
	for _, r := range s.Roots {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("the snapshot has no root %s", name)
	return fullRoot{}
}

// objects maps kind/name to the root each object hangs from.
func (s fullSnapshot) objects() map[string]string {
	out := map[string]string{}
	for _, o := range s.Objects {
		meta := o.Manifest["metadata"].(map[string]any)
		out[o.Manifest["kind"].(string)+"/"+meta["name"].(string)] = o.Root
	}
	return out
}

func (s fullSnapshot) manifest(t *testing.T, kind, name string) map[string]any {
	t.Helper()
	for _, o := range s.Objects {
		if o.Manifest["kind"] == kind && o.Manifest["metadata"].(map[string]any)["name"] == name {
			return o.Manifest
		}
	}
	t.Fatalf("the snapshot has no %s %s", kind, name)
	return nil
}

// routeOf is the one route of an IngressRoute.
func routeOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	routes := m["spec"].(map[string]any)["routes"].([]any)
	if len(routes) != 1 {
		t.Fatalf("%v has %d routes, want 1", m["metadata"], len(routes))
	}
	return routes[0].(map[string]any)
}

// A server in a progressive environment is the cell's two-Deployment canary: the workload of
// the direct path, with its Service, and a canary unit that holds the weighted routes to the
// TraefikService the operator alone writes, and the analysis. No Rollout, no TraefikService.
func TestCanarySnapshotHoldsTheCanaryUnit(t *testing.T) {
	s := decodeFull(t, mustSnapshot(t, snapshotInputs()["canary-autoscaled"]))
	canary := s.root(t, "shop-api-canary")
	if canary.Unit != "canary" {
		t.Fatalf("shop-api-canary is unit %q, want canary", canary.Unit)
	}
	if want := []string{"cd-api-example-org", "shop-api-routes"}; !slices.Equal(canary.RefersTo, want) {
		t.Fatalf("the canary refers to %v, want %v", canary.RefersTo, want)
	}
	if want := []int64{0, 20, 50, 100}; !slices.Equal(canary.Steps, want) {
		t.Fatalf("the canary's steps are %v, want the pro plan's %v", canary.Steps, want)
	}
	want := map[string]string{
		"Deployment/shop-api":                                        "shop-api-workload",
		"PodDisruptionBudget/shop-api-pdb":                           "shop-api-workload",
		"ScaledObject/shop-api-scaledobject":                         "shop-api-workload",
		"Service/shop-api":                                           "shop-api-workload",
		"ExternalSecret/shop-api-secrets-" + fixtureEnvSecretVersion: "shop-api-workload",
		"ExternalSecret/shop-api-secrets-" + fixtureAppSecretVersion: "shop-api-workload",
		"Middleware/shop-api-revision":                               "shop-api-workload",
		"Certificate/tls-shop-api":                                   "shop-api-routes",
		"Middleware/shop-api-body-limit":                             "shop-api-routes",
		"Middleware/shop-api-retry":                                  "shop-api-routes",
		"IngressRoute/shop-api":                                      "shop-api-routes",
		"Certificate/tls-cd-api-example-org":                         "cd-api-example-org",
		"IngressRoute/cd-api-example-org":                            "cd-api-example-org",
		"IngressRoute/shop-api-canary":                               "shop-api-canary",
		"IngressRoute/cd-api-example-org-canary":                     "shop-api-canary",
		"AnalysisTemplate/shop-api-canary":                           "shop-api-canary",
	}
	if got := s.objects(); len(got) != len(want) {
		t.Fatalf("objects %v, want %v", got, want)
	} else {
		for o, r := range want {
			if got[o] != r {
				t.Errorf("%s hangs from %q, want %q", o, got[o], r)
			}
		}
	}
	for _, pair := range [][2]string{{"shop-api", "shop-api-canary"}, {"cd-api-example-org", "cd-api-example-org-canary"}} {
		stable, weighted := s.manifest(t, "IngressRoute", pair[0]), s.manifest(t, "IngressRoute", pair[1])
		sr, wr := routeOf(t, stable), routeOf(t, weighted)
		if sr["priority"] != float64(10) || wr["priority"] != float64(20) {
			t.Errorf("%s has priority %v and %s %v, want 10 and 20", pair[0], sr["priority"], pair[1], wr["priority"])
		}
		if got := sr["services"].([]any); len(got) != 1 || got[0].(map[string]any)["name"] != "shop-api" || got[0].(map[string]any)["kind"] != nil {
			t.Errorf("the stable route %s goes to %v, want the Service shop-api", pair[0], got)
		}
		wantWeighted := []any{map[string]any{"kind": "TraefikService", "name": "shop-api-canary"}}
		if got := wr["services"]; !jsonEqual(t, got, wantWeighted) {
			t.Errorf("the weighted route %s goes to %v, want %v", pair[1], got, wantWeighted)
		}
		if meta := weighted["metadata"].(map[string]any); meta["annotations"] != nil {
			t.Errorf("the weighted route %s carries annotations %v: it is the canary's, not a domain's", pair[1], meta["annotations"])
		}
		// Apart from the backend, the name, the priority and the revision Middleware, the
		// weighted route is the stable one: the same hosts, entry points, other middlewares and
		// TLS. The stable route ends with the revision Middleware; the weighted route, which
		// splits the requests between two instances, does not have it.
		sm := sr["middlewares"].([]any)
		if last := sm[len(sm)-1].(map[string]any)["name"]; last != "shop-api-revision" {
			t.Errorf("the stable route %s ends with Middleware %v, want shop-api-revision", pair[0], last)
		}
		sr["middlewares"] = sm[:len(sm)-1]
		for _, m := range []map[string]any{stable, weighted} {
			r := routeOf(t, m)
			delete(r, "services")
			delete(r, "priority")
		}
		if !jsonEqual(t, stable["spec"], weighted["spec"]) {
			t.Errorf("the weighted route %s matches other traffic than %s: %v and %v", pair[1], pair[0], weighted["spec"], stable["spec"])
		}
	}
	analysis := s.manifest(t, "AnalysisTemplate", "shop-api-canary")["spec"].(map[string]any)
	if !jsonEqual(t, analysis["args"], []any{map[string]any{"name": "traefik-service"}}) {
		t.Errorf("the analysis takes args %v, want only traefik-service, which the operator fills", analysis["args"])
	}
	query := analysis["metrics"].([]any)[0].(map[string]any)["provider"].(map[string]any)["prometheus"].(map[string]any)["query"].(string)
	if strings.Count(query, `service="{{args.traefik-service}}"`) != 2 {
		t.Errorf("the analysis does not measure the candidate the operator names: %s", query)
	}
}

func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	ja, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	jb, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(ja, jb)
}

// The delivery strategy is not what the pods run: a server keeps its workload instance, its
// objects and its content, whether the environment delivers it by canary or not.
func TestCanaryKeepsTheDirectWorkload(t *testing.T) {
	for _, name := range []string{"manual", "autoscaled"} {
		t.Run(name, func(t *testing.T) {
			canaryIn := snapshotInputs()["canary-"+name]
			directIn := canaryIn
			directIn.ProgressiveDelivery = false
			c, d := decodeFull(t, mustSnapshot(t, canaryIn)), decodeFull(t, mustSnapshot(t, directIn))
			if a, b := c.root(t, "shop-api-workload").Content, d.root(t, "shop-api-workload").Content; a != b {
				t.Fatalf("the canary's workload content %s is not the direct one's %s", a, b)
			}
			for _, o := range d.Objects {
				if o.Root != "shop-api-workload" {
					continue
				}
				meta := o.Manifest["metadata"].(map[string]any)
				if got := c.manifest(t, o.Manifest["kind"].(string), meta["name"].(string)); !jsonEqual(t, got, o.Manifest) {
					t.Errorf("the canary's %s %s differs from the direct one's", o.Manifest["kind"], meta["name"])
				}
			}
			if c.root(t, "shop-api-workload").Delivery != "progressive" || d.root(t, "shop-api-workload").Delivery != "direct" {
				t.Fatalf("delivery %q and %q, want progressive and direct",
					c.root(t, "shop-api-workload").Delivery, d.root(t, "shop-api-workload").Delivery)
			}
		})
	}
}

// The steps are the plan's, each a weight of the candidate, from 0 to 100.
func TestCanaryStepsFollowThePlan(t *testing.T) {
	for plan, want := range map[string][]int64{
		"starter":    {0, 50, 100},
		"pro":        {0, 20, 50, 100},
		"team":       {0, 10, 30, 60, 100},
		"enterprise": {0, 10, 30, 60, 100},
	} {
		t.Run(plan, func(t *testing.T) {
			in := snapshotInputs()["canary-manual"]
			in.Plan = plan
			if got := decodeFull(t, mustSnapshot(t, in)).root(t, "shop-api-canary").Steps; !slices.Equal(got, want) {
				t.Fatalf("steps %v, want %v", got, want)
			}
		})
	}
}

// A canary of other steps is another canary: its content follows them.
func TestCanaryContentFollowsTheSteps(t *testing.T) {
	content := func(plan string) string {
		in := snapshotInputs()["canary-manual"]
		in.Plan = plan
		return decodeFull(t, mustSnapshot(t, in)).root(t, "shop-api-canary").Content
	}
	if starter, pro := content("starter"), content("pro"); starter == pro {
		t.Fatalf("the starter and pro canaries have one content %s", starter)
	}
}

// Without Prometheus there is nothing to measure: the canary has no analysis, and the rest of
// it is the same.
func TestCanaryWithoutPrometheusHasNoAnalysis(t *testing.T) {
	in := snapshotInputs()["canary-manual"]
	in.PrometheusAddress = ""
	s := decodeFull(t, mustSnapshot(t, in))
	objects := s.objects()
	if _, ok := objects["AnalysisTemplate/shop-api-canary"]; ok {
		t.Fatal("a canary without Prometheus renders an analysis")
	}
	if objects["IngressRoute/shop-api-canary"] != "shop-api-canary" {
		t.Fatalf("a canary without Prometheus loses its weighted route: %v", objects)
	}
}

// A server that scales to zero, and a worker, are delivered directly in a progressive
// environment (§6.8 of the plan): no canary unit, and the workload says why, so the cell does
// not guess.
func TestScaleToZeroAndWorkersRenderDirectInAProgressiveEnvironment(t *testing.T) {
	zero := snapshotInputs()["canary-scale-to-zero"]
	worker := snapshotInputs()["worker-autoscaled"]
	worker.ProgressiveDelivery = true
	for name, c := range map[string]struct {
		in       RenderInput
		workload string
		reason   string
	}{
		"scale to zero": {zero, "shop-api-workload", "scaleToZero"},
		"worker":        {worker, "shop-jobs-workload", "worker"},
	} {
		t.Run(name, func(t *testing.T) {
			s := decodeFull(t, mustSnapshot(t, c.in))
			for _, r := range s.Roots {
				if r.Unit == "canary" {
					t.Fatalf("root %s is a canary", r.Name)
				}
			}
			if w := s.root(t, c.workload); w.Delivery != "direct" || w.DirectReason != c.reason {
				t.Fatalf("delivery %q because %q, want direct because %q", w.Delivery, w.DirectReason, c.reason)
			}
			for _, o := range s.Objects {
				if k := o.Manifest["kind"]; k == "Rollout" || k == "TraefikService" || k == "AnalysisTemplate" {
					t.Fatalf("a direct delivery renders a %s", k)
				}
			}
			// Apart from the reason, the snapshot is the direct environment's.
			direct := c.in
			direct.ProgressiveDelivery = false
			d := decodeFull(t, mustSnapshot(t, direct))
			if w := d.root(t, c.workload); w.Delivery != "direct" || w.DirectReason != "environment" {
				t.Fatalf("outside a progressive environment: delivery %q because %q, want direct because of the environment", w.Delivery, w.DirectReason)
			}
			if !jsonEqual(t, s.Objects, d.Objects) {
				t.Fatal("the objects differ from the direct environment's")
			}
		})
	}
}

// Each workload declares its role and the floor of its replicas, the minimum the scale
// admission holds it to: the ScaledObject's minimum when it scales, its replicas when not.
func TestWorkloadRootsDeclareRoleAndFloor(t *testing.T) {
	m := snapshotInputs()
	for name, c := range map[string]struct {
		in       RenderInput
		workload string
		role     string
		floor    int64
	}{
		"manual":        {m["direct-manual"], "shop-api-workload", "server", 2},
		"autoscaled":    {m["direct-autoscaled"], "shop-api-workload", "server", 2},
		"scale to zero": {m["direct-scale-to-zero"], "shop-api-workload", "server", 0},
		"worker":        {m["worker-autoscaled"], "shop-jobs-workload", "worker", 1},
		"canary":        {m["canary-manual"], "shop-api-workload", "server", 2},
	} {
		t.Run(name, func(t *testing.T) {
			w := decodeFull(t, mustSnapshot(t, c.in)).root(t, c.workload)
			if w.Role != c.role || w.MinReplicas == nil || *w.MinReplicas != c.floor {
				t.Fatalf("role %q, minReplicas %v, want %q and %d", w.Role, w.MinReplicas, c.role, c.floor)
			}
		})
	}
	// One replica more on a manual server is one more on its floor.
	in := m["direct-manual"]
	in.Apps = slices.Clone(in.Apps)
	in.Apps[0].Replicas = 3
	if w := decodeFull(t, mustSnapshot(t, in)).root(t, "shop-api-workload"); *w.MinReplicas != 3 {
		t.Fatalf("a manual server of 3 replicas declares a floor of %d", *w.MinReplicas)
	}
}

// Only the workload carries role, floor and delivery, and only the canary carries steps.
func TestSnapshotFieldsBelongToTheirUnit(t *testing.T) {
	s := decodeFull(t, mustSnapshot(t, snapshotInputs()["canary-autoscaled"]))
	for _, r := range s.Roots {
		workloadFields := r.Role != "" || r.MinReplicas != nil || r.Delivery != "" || r.DirectReason != ""
		if r.Unit != "workload" && workloadFields {
			t.Errorf("%s root %s carries a workload's fields", r.Unit, r.Name)
		}
		if r.Unit != "canary" && r.Steps != nil {
			t.Errorf("%s root %s carries steps", r.Unit, r.Name)
		}
	}
}

// The operator level a revision requires is read from its snapshot alone: 2 when a canary
// runs, which an operator without the canary must not act on, 1 otherwise.
func TestSnapshotOperatorLevel(t *testing.T) {
	m := snapshotInputs()
	for name, want := range map[string]int{"canary-manual": 2, "canary-autoscaled": 2, "canary-scale-to-zero": 1, "direct-manual": 1, "worker-autoscaled": 1} {
		t.Run(name, func(t *testing.T) {
			raw := mustSnapshot(t, m[name])
			for range 2 {
				got, err := SnapshotOperatorLevel(raw)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("level %d, want %d", got, want)
				}
			}
		})
	}
	if _, err := SnapshotOperatorLevel([]byte(`{"schemaVersion":1,"roots":[`)); !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatalf("a snapshot that does not decode: %v, want ErrSnapshotInvalid", err)
	}
	if _, err := SnapshotOperatorLevel([]byte(`{"schemaVersion":2,"roots":[],"objects":[]}`)); !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatalf("another schema version: %v, want ErrSnapshotInvalid", err)
	}
}

// Two servers in one progressive environment are two canaries, each its own unit.
func TestEachServerHasItsOwnCanary(t *testing.T) {
	in := snapshotInputs()["canary-manual"]
	in.Apps = append(slices.Clone(in.Apps), AppManifestInput{
		Name: "web", Type: ServiceTypeServer, Port: 3000, ImageRef: "registry.example/web" + fixtureDigest,
	})
	s := decodeFull(t, mustSnapshot(t, in))
	if want := []string{"shop-web-routes"}; !slices.Equal(s.root(t, "shop-web-canary").RefersTo, want) {
		t.Fatalf("shop-web-canary refers to %v, want %v", s.root(t, "shop-web-canary").RefersTo, want)
	}
	if got := s.objects()["IngressRoute/shop-web-canary"]; got != "shop-web-canary" {
		t.Fatalf("the web's weighted route hangs from %q", got)
	}
	if got := s.objects()["IngressRoute/shop-api-canary"]; got != "shop-api-canary" {
		t.Fatalf("the api's weighted route hangs from %q", got)
	}
}

// A weighted route is named after its stable route: when that name is another object's, the
// snapshot is refused rather than hold one object twice.
func TestCanaryRouteThatTakesAnotherObjectsNameIsRefused(t *testing.T) {
	in := snapshotInputs()["canary-manual"]
	in.Apps = slices.Clone(in.Apps)
	in.Apps[0].CustomDomains = []CustomDomainInput{{Domain: "api.example.org", ID: "d1"}, {Domain: "api.example.org.canary", ID: "d2"}}
	if _, err := RenderSnapshot(in); !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "two objects are") {
		t.Fatalf("want ErrSnapshotInvalid for two objects of one name, got %v", err)
	}
}

// Two backends Traefik takes for one would send two apps' traffic through one weighted
// service: Traefik joins a backend's namespace and name, and folds every run of separators
// into one '-'.
func TestBackendsTraefikTakesForOneAreRefused(t *testing.T) {
	in := snapshotInputs()["canary-manual"]
	in.Apps = []AppManifestInput{
		{Name: "cart-v2", Type: ServiceTypeServer, Port: 8080, ImageRef: "registry.example/cart" + fixtureDigest},
		{Name: "cart--v2", Type: ServiceTypeServer, Port: 8080, ImageRef: "registry.example/cart" + fixtureDigest},
	}
	if _, err := RenderSnapshot(in); !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "for one backend") {
		t.Fatalf("want ErrSnapshotInvalid for two backends of one Traefik name, got %v", err)
	}
	in.Apps[1].Name = "cart-v3"
	mustSnapshot(t, in)
	// Services are named apart by their port and configuration: a direct environment of the
	// same two apps is delivered.
	in.ProgressiveDelivery = false
	in.Apps[1].Name, in.Apps[1].Port = "cart--v2", 3000
	mustSnapshot(t, in)
}

// The cell reads a ScaledObject KEDA reconciles: a name of at most 63 characters and counts
// that are int32. The deploy path checks the name for a Rollout's render, which makes no
// ScaledObject for a canary; the snapshot makes one.
func TestSnapshotRefusesAScaledObjectTheCellCannotRun(t *testing.T) {
	long := snapshotInputs()["canary-autoscaled"]
	long.Apps = slices.Clone(long.Apps)
	long.Apps[0].Name = strings.Repeat("a", 46)
	long.Apps[0].CustomDomains = nil
	if _, err := RenderSnapshot(long); !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "KEDA reconciles at most 63") {
		t.Fatalf("a ScaledObject name of 64 characters: %v, want ErrSnapshotInvalid", err)
	}
	// The cell names the ScaledObject after its Deployment's instance, 9 characters longer.
	long.Apps[0].Name = strings.Repeat("a", 37)
	if _, err := RenderSnapshot(long); !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "names it per root") {
		t.Fatalf("a ScaledObject name of 55 characters: %v, want ErrSnapshotInvalid", err)
	}
	long.Apps[0].Name = strings.Repeat("a", 36)
	mustSnapshot(t, long)
	big := snapshotInputs()["canary-autoscaled"]
	big.Apps = slices.Clone(big.Apps)
	scaling := *big.Apps[0].Autoscaling
	scaling.MaxReplicas = 1 << 31
	big.Apps[0].Autoscaling = &scaling
	if _, err := RenderSnapshot(big); !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "maxReplicaCount") {
		t.Fatalf("a maximum of 2^31 replicas: %v, want ErrSnapshotInvalid", err)
	}
	inverted := snapshotInputs()["canary-autoscaled"]
	inverted.Apps = slices.Clone(inverted.Apps)
	bounds := *inverted.Apps[0].Autoscaling
	bounds.MinReplicas, bounds.MaxReplicas = 4, 3
	inverted.Apps[0].Autoscaling = &bounds
	if _, err := RenderSnapshot(inverted); !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "above maxReplicaCount") {
		t.Fatalf("a minimum of 4 over a maximum of 3: %v, want ErrSnapshotInvalid", err)
	}
}
