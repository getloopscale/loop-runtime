// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package manifests

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getloopscale/loop-runtime/pkg/cellapi"
)

var updateCellSnapshotFixtures = flag.Bool("update-cell-snapshot-fixtures", false,
	"rewrite testdata/cell-snapshot from the renderer")

// cellSnapshotDir holds the snapshots the renderer produces, one per modality it can deliver
// to a cell. The operators module reads them as the cell does (operators/internal/celldelivery).
const cellSnapshotDir = "testdata/cell-snapshot"

// snapshotModalities are the modalities of cellDeliveryModalities a snapshot carries: direct
// and canary delivery with each scaling mode (a canary that scales to zero is delivered
// directly), and a worker.
var snapshotModalities = []string{
	"direct-manual", "direct-autoscaled", "direct-scale-to-zero",
	"canary-manual", "canary-autoscaled", "canary-scale-to-zero",
	"worker-autoscaled", "canary-mixed", "cell-level-mixed", "direct-paused",
}

// The secret versions the snapshot fixtures pin.
const (
	fixtureEnvSecretVersion = "3a6f1c2e-8b4d-4f7a-9e05-1d2c3b4a5f60"
	fixtureAppSecretVersion = "c4d5e6f7-0a1b-4c2d-9e3f-4a5b6c7d8e9f"
)

// snapshotInputs are the renders of the snapshot fixtures: those of cellDeliveryModalities;
// canary-mixed, a progressive environment with a canary beside a server at zero and a
// worker, delivered directly; and cell-level-mixed, the same environment on a cell whose
// operator runs no canary.
func snapshotInputs() map[string]RenderInput {
	m := cellDeliveryModalities()
	mixed := m["canary-autoscaled"]
	mixed.Environment = "canary-mixed"
	mixed.Apps = append(slices.Clone(mixed.Apps),
		AppManifestInput{
			Name: "web", Type: ServiceTypeServer, Port: 3000, ImageRef: "registry.example/web" + fixtureDigest,
			Autoscaling: &AutoscalingConfig{MinReplicas: 0, MaxReplicas: 3},
		},
		AppManifestInput{
			Name: "jobs", Type: ServiceTypeWorker, ImageRef: "registry.example/jobs" + fixtureDigest,
			Autoscaling: &AutoscalingConfig{MinReplicas: 1, MaxReplicas: 4, TargetCPU: 70},
		})
	m["canary-mixed"] = mixed
	// cell-level-mixed is canary-mixed for a cell whose operator runs no canary: every
	// workload is delivered directly, and each says why.
	belowCanary := mixed
	belowCanary.Environment = "cell-level-mixed"
	belowCanary.CellOperatorLevel = 1
	m["cell-level-mixed"] = belowCanary
	// A snapshot pins the secret versions the apps run with: the environment's, and api's
	// own, which holds the secret api declares.
	for name, in := range m {
		in.EnvironmentSecretVersion = &SecretVersionPin{ID: fixtureEnvSecretVersion, Names: []string{"LOG_TOKEN"}}
		in.Apps = slices.Clone(in.Apps)
		for i := range in.Apps {
			if in.Apps[i].Name == "api" {
				in.Apps[i].SecretVersion = &SecretVersionPin{ID: fixtureAppSecretVersion, Names: []string{"DATABASE_URL"}}
			}
		}
		m[name] = in
	}
	return m
}

func writeFixture(t *testing.T, path string, b []byte) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

type decodedSnapshot struct {
	SchemaVersion int `json:"schemaVersion"`
	Roots         []struct {
		Name     string   `json:"name"`
		Unit     string   `json:"unit"`
		Content  string   `json:"content"`
		RefersTo []string `json:"refersTo"`
	} `json:"roots"`
	Objects []struct {
		Root     string         `json:"root"`
		Manifest map[string]any `json:"manifest"`
	} `json:"objects"`
}

func decodeSnapshot(t *testing.T, raw []byte) decodedSnapshot {
	t.Helper()
	var s decodedSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode the snapshot: %v", err)
	}
	return s
}

// mustSnapshot renders in's snapshot, an app at zero included: the shape of the snapshot is
// tested apart from its refusal on an operator cell (snapshot_scale_to_zero_test.go).
func mustSnapshot(t *testing.T, in RenderInput) []byte {
	t.Helper()
	raw, err := renderSnapshot(in)
	if err != nil {
		t.Fatalf("RenderSnapshot: %v", err)
	}
	return raw
}

func rootContent(t *testing.T, raw []byte, name string) string {
	t.Helper()
	for _, r := range decodeSnapshot(t, raw).Roots {
		if r.Name == name {
			return r.Content
		}
	}
	t.Fatalf("the snapshot has no root %s", name)
	return ""
}

// The shared fixtures are the renderer's output byte for byte, and each .sha256 is the digest
// of its file, which is the digest the outbox stores for the revision.
func TestSnapshotFixturesAreTheRenderersOutput(t *testing.T) {
	modalities := snapshotInputs()
	for _, name := range snapshotModalities {
		t.Run(name, func(t *testing.T) {
			got := mustSnapshot(t, modalities[name])
			sum := sha256.Sum256(got)
			digest := hex.EncodeToString(sum[:]) + "\n"
			path := filepath.Join(cellSnapshotDir, name+".json")
			if *updateCellSnapshotFixtures {
				// The checksum first, then the file, each through a rename: an interrupted
				// update leaves a pair this test refuses, never one it takes.
				writeFixture(t, path+".sha256", []byte(digest))
				writeFixture(t, path, got)
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update-cell-snapshot-fixtures)", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("the renderer's snapshot of %s differs from %s (run with -update-cell-snapshot-fixtures)", name, path)
			}
			recorded, err := os.ReadFile(path + ".sha256")
			if err != nil {
				t.Fatal(err)
			}
			if string(recorded) != digest {
				t.Fatalf("%s.sha256 records %q, the file hashes to %q", path, recorded, digest)
			}
		})
	}
	if !*updateCellSnapshotFixtures {
		return
	}
	// No fixture of a modality the renderer no longer produces stays behind.
	paths, err := filepath.Glob(filepath.Join(cellSnapshotDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if !slices.Contains(snapshotModalities, strings.TrimSuffix(filepath.Base(p), ".json")) {
			t.Errorf("%s is not produced by the renderer", p)
		}
	}
}

// One content, one encoding: the same input gives the same bytes, and so does the same input
// with its apps and their domains in another order.
func TestSnapshotIsCanonical(t *testing.T) {
	in := snapshotInputs()["direct-manual"]
	in.Apps = append(in.Apps, AppManifestInput{
		Name: "jobs", Type: ServiceTypeWorker, ImageRef: "registry.example/jobs" + fixtureDigest,
	})
	in.Apps[0].CustomDomains = append(in.Apps[0].CustomDomains, CustomDomainInput{Domain: "www.example.org", ID: "d2"})
	first := mustSnapshot(t, in)
	if again := mustSnapshot(t, in); !bytes.Equal(first, again) {
		t.Fatal("two renders of one input give two encodings")
	}
	reordered := in
	reordered.Apps = []AppManifestInput{in.Apps[1], in.Apps[0]}
	reordered.Apps[1].CustomDomains = []CustomDomainInput{in.Apps[0].CustomDomains[1], in.Apps[0].CustomDomains[0]}
	if got := mustSnapshot(t, reordered); !bytes.Equal(first, got) {
		t.Fatal("the same apps and domains in another order give another encoding")
	}
}

// The units of a server and their references, as the cell reads them: the domain uses the
// routes, the routes use the workload and the workload belongs to the component. Each object
// hangs from the unit whose lifecycle it shares.
func TestSnapshotGroupsEachObjectUnderItsUnit(t *testing.T) {
	s := decodeSnapshot(t, mustSnapshot(t, snapshotInputs()["direct-autoscaled"]))
	if s.SchemaVersion != 1 {
		t.Fatalf("schemaVersion %d, want 1", s.SchemaVersion)
	}
	type root struct{ unit, refersTo string }
	got := map[string]root{}
	for _, r := range s.Roots {
		got[r.Name] = root{r.Unit, strings.Join(r.RefersTo, ",")}
	}
	want := map[string]root{
		"shop-api":           {"component", ""},
		"shop-api-workload":  {"workload", "shop-api"},
		"shop-api-routes":    {"routes", "shop-api-workload"},
		"cd-api-example-org": {"domain", "shop-api-routes"},
	}
	if len(got) != len(want) {
		t.Fatalf("roots %v, want %v", got, want)
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("root %s is %+v, want %+v", name, got[name], w)
		}
	}
	objects := map[string]string{}
	for _, o := range s.Objects {
		meta := o.Manifest["metadata"].(map[string]any)
		objects[o.Manifest["kind"].(string)+"/"+meta["name"].(string)] = o.Root
	}
	wantObjects := map[string]string{
		"Deployment/shop-api":                                        "shop-api-workload",
		"PodDisruptionBudget/shop-api-pdb":                           "shop-api-workload",
		"ScaledObject/shop-api-scaledobject":                         "shop-api-workload",
		"Service/shop-api":                                           "shop-api-workload",
		"ExternalSecret/shop-api-secrets-" + fixtureEnvSecretVersion: "shop-api-workload",
		"ExternalSecret/shop-api-secrets-" + fixtureAppSecretVersion: "shop-api-workload",
		"Middleware/shop-api-revision":                               "shop-api-workload",
		"Certificate/tls-shop-api":                                   "shop-api",
		"Middleware/shop-api-body-limit":                             "shop-api-routes",
		"Middleware/shop-api-retry":                                  "shop-api-routes",
		"IngressRoute/shop-api":                                      "shop-api-routes",
		"Certificate/tls-cd-api-example-org":                         "shop-api",
		"IngressRoute/cd-api-example-org":                            "cd-api-example-org",
	}
	if len(objects) != len(wantObjects) {
		t.Fatalf("objects %v, want %v", objects, wantObjects)
	}
	for o, r := range wantObjects {
		if objects[o] != r {
			t.Errorf("%s hangs from %q, want %q", o, objects[o], r)
		}
	}
}

// The workload's content is the digest of what its pods run. Each field that changes the pod
// template changes it, so the revision gets a new workload instance.
func TestWorkloadDigestFollowsWhatThePodsRun(t *testing.T) {
	base := snapshotInputs()["direct-manual"]
	before := rootContent(t, mustSnapshot(t, base), "shop-api-workload")
	cases := map[string]func(in *RenderInput){
		"image": func(in *RenderInput) { in.Apps[0].ImageRef = "registry.example/api@sha256:" + strings.Repeat("f", 64) },
		"env":   func(in *RenderInput) { in.Apps[0].Env = map[string]string{"MODE": "fast"} },
		"port":  func(in *RenderInput) { in.Apps[0].Port = 9090 },
		"secrets": func(in *RenderInput) {
			in.Apps[0].SecretVersion = &SecretVersionPin{ID: "e1f2a3b4-c5d6-4e7f-8a9b-0c1d2e3f4a5b", Names: []string{"DATABASE_URL"}}
		},
		"probes":    func(in *RenderInput) { in.Apps[0].HealthPath = "/ready" },
		"resources": func(in *RenderInput) { in.DefaultMemoryLimit = "1Gi" },
		"priority":  func(in *RenderInput) { in.Plan = "enterprise" },
		"build":     func(in *RenderInput) { in.BuildID = "build-2" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			in := base
			in.Apps = slices.Clone(base.Apps)
			change(&in)
			if after := rootContent(t, mustSnapshot(t, in), "shop-api-workload"); after == before {
				t.Fatalf("changing the %s keeps the workload's content %s", name, before)
			}
		})
	}
}

// A revision of scale, routes or domains alone keeps the workload's content, so the cell
// reuses the instance that serves.
func TestWorkloadDigestIgnoresScaleRoutesAndDomains(t *testing.T) {
	base := snapshotInputs()["direct-manual"]
	before := rootContent(t, mustSnapshot(t, base), "shop-api-workload")
	cases := map[string]func(in *RenderInput){
		"replicas": func(in *RenderInput) { in.Apps[0].Replicas = 5 },
		"autoscaling": func(in *RenderInput) {
			in.Apps[0].Autoscaling = &AutoscalingConfig{MinReplicas: 2, MaxReplicas: 6, TargetCPU: 60}
		},
		"domains":    func(in *RenderInput) { in.Apps[0].CustomDomains = nil },
		"body limit": func(in *RenderInput) { in.AppRequestBodyLimit = 8 << 20 },
		"issuer":     func(in *RenderInput) { in.ClusterIssuerName = "other-issuer" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			in := base
			in.Apps = slices.Clone(base.Apps)
			change(&in)
			if after := rootContent(t, mustSnapshot(t, in), "shop-api-workload"); after != before {
				t.Fatalf("changing the %s changes the workload's content from %s to %s", name, before, after)
			}
		})
	}
}

// The component's content names the component, not a release: a new build keeps it.
func TestComponentContentOutlivesReleases(t *testing.T) {
	base := snapshotInputs()["direct-manual"]
	next := base
	next.Apps = slices.Clone(base.Apps)
	next.Apps[0].ImageRef = "registry.example/api@sha256:" + strings.Repeat("e", 64)
	next.BuildID, next.ReleaseID = "build-2", "release-2"
	if a, b := rootContent(t, mustSnapshot(t, base), "shop-api"), rootContent(t, mustSnapshot(t, next), "shop-api"); a != b {
		t.Fatalf("a new release changes the component's content from %s to %s", a, b)
	}
	worker := base
	worker.Apps = slices.Clone(base.Apps)
	worker.Apps[0].Type = ServiceTypeWorker
	if a, b := rootContent(t, mustSnapshot(t, base), "shop-api"), rootContent(t, mustSnapshot(t, worker), "shop-api"); a == b {
		t.Fatal("a server and a worker of the same name have one component content")
	}
}

// The cell keeps a Certificate's name from one revision to the next, since a new one would
// issue the certificate again, and it applies an object only on the root that controls it. So
// a Certificate hangs from a root every revision of its component shares: a revision that
// changes the routes or a domain's route, such as a pause that leads them to the paused
// responder, keeps the root and its content, where a routes or domain root would be a new one
// that the Certificate of the revision before does not hang from.
func TestACertificateHangsFromARootEveryRevisionOfItsComponentShares(t *testing.T) {
	base := snapshotInputs()["direct-autoscaled"]
	certificates := func(raw []byte) map[string]string {
		s := decodeSnapshot(t, raw)
		content := map[string]string{}
		for _, r := range s.Roots {
			content[r.Name] = r.Content
		}
		held := map[string]string{}
		for _, o := range s.Objects {
			if o.Manifest["kind"] == "Certificate" {
				meta := o.Manifest["metadata"].(map[string]any)
				held[meta["name"].(string)] = o.Root + "@" + content[o.Root]
			}
		}
		return held
	}
	before := certificates(mustSnapshot(t, base))
	if len(before) != 2 {
		t.Fatalf("the render holds the Certificates %v, want the app's and its custom domain's", before)
	}
	cases := map[string]func(in *RenderInput){
		"pause":      func(in *RenderInput) { in.Paused = true },
		"body limit": func(in *RenderInput) { in.AppRequestBodyLimit = 8 << 20 },
		"image": func(in *RenderInput) {
			in.Apps[0].ImageRef = "registry.example/api@sha256:" + strings.Repeat("e", 64)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			in := base
			in.Apps = slices.Clone(base.Apps)
			change(&in)
			after := certificates(mustSnapshot(t, in))
			for cert, root := range before {
				if after[cert] != root {
					t.Errorf("Certificate %s hangs from %s, and after the %s from %s: the cell would find it controlled by another root", cert, root, name, after[cert])
				}
			}
		})
	}
}

// A snapshot is bounded twice, at the API, before it reaches the outbox: its canonical bytes
// at MaxDecodedSnapshotBytes, what the cell may hold, and their gzip at MaxSnapshotBytes,
// what travels. Canonical bytes past MaxSnapshotBytes are taken while their gzip fits.
func TestSnapshotAboveTheCeilingIsRefused(t *testing.T) {
	withPayload := func(value string) RenderInput {
		in := snapshotInputs()["direct-manual"]
		in.Apps = slices.Clone(in.Apps)
		in.Apps[0].Env = map[string]string{"PAYLOAD": value}
		return in
	}
	base := len(mustSnapshot(t, withPayload(strings.Repeat("a", 1000))))
	// The value appears once, in the Deployment: each byte more of it is one byte more of the
	// canonical snapshot.
	n := 1000 + MaxDecodedSnapshotBytes - base
	if got := len(mustSnapshot(t, withPayload(strings.Repeat("a", n)))); got != MaxDecodedSnapshotBytes {
		t.Fatalf("the snapshot with a payload of %d bytes is %d bytes, want %d", n, got, MaxDecodedSnapshotBytes)
	}
	if _, err := RenderSnapshot(withPayload(strings.Repeat("a", n+1))); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("want ErrSnapshotTooLarge one canonical byte above the ceiling, got %v", err)
	}
	// Bytes gzip cannot shrink: past MaxSnapshotBytes of canonical bytes, their gzip is too.
	noise := make([]byte, MaxSnapshotBytes)
	rand.New(rand.NewSource(1)).Read(noise)
	if _, err := RenderSnapshot(withPayload(base64.StdEncoding.EncodeToString(noise))); !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("want ErrSnapshotTooLarge for a gzip above MaxSnapshotBytes, got %v", err)
	}
}

// The largest render of a revision, MaxSnapshotComponents servers, leaves room as it
// travels: its gzip takes at most a quarter of MaxSnapshotBytes, so an object more per
// component does not take a revision past what a cell takes.
func TestTheLargestRenderLeavesRoomAsItTravels(t *testing.T) {
	in := snapshotInputs()["direct-manual"]
	app := in.Apps[0]
	in.Apps = nil
	for i := range MaxSnapshotComponents {
		a := app
		a.Name, a.CustomDomains = fmt.Sprintf("app-%02d", i), nil
		in.Apps = append(in.Apps, a)
	}
	raw := mustSnapshot(t, in)
	encoded, err := cellapi.EncodeSnapshotGzip(raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d components: %d canonical bytes, %d as they travel (%.1f%% of %d)", MaxSnapshotComponents,
		len(raw), len(encoded), 100*float64(len(encoded))/MaxSnapshotBytes, MaxSnapshotBytes)
	if len(encoded) > MaxSnapshotBytes/4 {
		t.Fatalf("%d components travel in %d bytes, above a quarter of %d", MaxSnapshotComponents, len(encoded), MaxSnapshotBytes)
	}
}

// A revision certifies only when one status reports every component of it, and a status
// holds at most 64: a render of 65 components is refused, one of 64 is not.
func TestSnapshotHoldsAtMostTheComponentsOneStatusReports(t *testing.T) {
	withApps := func(n int) RenderInput {
		in := snapshotInputs()["direct-manual"]
		app := in.Apps[0]
		in.Apps = nil
		for i := range n {
			a := app
			a.Name, a.CustomDomains = fmt.Sprintf("app-%02d", i), nil
			in.Apps = append(in.Apps, a)
		}
		return in
	}
	if _, err := RenderSnapshot(withApps(MaxSnapshotComponents)); err != nil {
		t.Fatalf("a render of %d components: %v", MaxSnapshotComponents, err)
	}
	if _, err := RenderSnapshot(withApps(MaxSnapshotComponents + 1)); !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatalf("a render of %d components: %v, want ErrSnapshotInvalid", MaxSnapshotComponents+1, err)
	}
}

// A render without apps has no units, and the cell refuses a snapshot without roots.
func TestSnapshotWithoutAppsIsRefused(t *testing.T) {
	in := snapshotInputs()["direct-manual"]
	in.Apps = nil
	if _, err := RenderSnapshot(in); !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatalf("want ErrSnapshotInvalid without apps, got %v", err)
	}
}

// A root's name is a DNS label: an app whose workload root name would not fit is refused.
func TestSnapshotRefusesARootNameAboveALabel(t *testing.T) {
	in := snapshotInputs()["direct-manual"]
	in.Apps = slices.Clone(in.Apps)
	in.Apps[0].Name = strings.Repeat("a", 50)
	_, err := RenderSnapshot(in)
	if !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatalf("want ErrSnapshotInvalid for a root name of %d characters, got %v", len(in.ProjectID)+len(in.Apps[0].Name)+len("--workload"), err)
	}
}

// The cell names each object after its root, 9 characters longer than its name here: a name
// that would not stay a DNS label in the cell is refused here (celldelivery.InstanceName).
func TestSnapshotRefusesANameTheCellCannotNamePerRoot(t *testing.T) {
	in := snapshotInputs()["direct-manual"]
	in.Apps = slices.Clone(in.Apps)
	// shop-<app>-scaledobject, which the permanent scale chain gives every app, is the
	// longest name the cell names per root.
	in.Apps[0].Name = strings.Repeat("a", 37)
	if _, err := RenderSnapshot(in); !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "names it per root") {
		t.Fatalf("a ScaledObject name of 55 characters: %v, want ErrSnapshotInvalid", err)
	}
	in.Apps[0].Name = strings.Repeat("a", 36)
	mustSnapshot(t, in)
}

// An object of a kind no unit holds is refused, not hung from a unit at random.
func TestSnapshotRefusesAKindNoUnitHolds(t *testing.T) {
	in := snapshotInputs()["direct-manual"]
	perApp, _, err := renderAppDocs(in, true)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := newRenderScope(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := appSnapshot(scope, false, false, in.Apps[0], perApp[0]); err != nil {
		t.Fatalf("the app's own documents: %v", err)
	}
	rollout := K8sDoc{Kind: "Rollout", Name: "shop-api-extra", YAML: "apiVersion: argoproj.io/v1alpha1\nkind: Rollout\nmetadata:\n  name: shop-api-extra\n"}
	_, _, err = appSnapshot(scope, false, false, in.Apps[0], append(perApp[0], rollout))
	if !errors.Is(err, ErrSnapshotInvalid) || !strings.Contains(err.Error(), "no unit holds a Rollout") {
		t.Fatalf("want ErrSnapshotInvalid naming the Rollout, got %v", err)
	}
}

// The order of the apps does not change a snapshot's encoding.
func TestSnapshotIgnoresTheOrderOfTheApps(t *testing.T) {
	in := snapshotInputs()["direct-scale-to-zero"]
	second := in.Apps[0]
	second.Name = "aa-api"
	second.CustomDomains = nil
	in.Apps = append(slices.Clone(in.Apps), second)
	reordered := in
	reordered.Apps = []AppManifestInput{in.Apps[1], in.Apps[0]}
	if !bytes.Equal(mustSnapshot(t, in), mustSnapshot(t, reordered)) {
		t.Fatal("the same apps in another order give another encoding")
	}
}

// A custom domain long enough to be cut still renders a snapshot in which every IngressRoute
// the cell names per root, the canary's weighted copy of the domain route included, leaves
// room for the cell's 9-character suffix: at most 54 characters (#1709).
func TestSnapshotLongCustomDomainFitsThePerRootLimit(t *testing.T) {
	domains := map[string]string{
		"52": strings.Repeat("a", 40) + ".example.com",
		"70": strings.Repeat("b", 58) + ".example.com",
	}
	for _, modality := range []string{"direct-manual", "canary-autoscaled"} {
		for length, domain := range domains {
			t.Run(modality+"/"+length, func(t *testing.T) {
				in := snapshotInputs()[modality]
				in.Apps = slices.Clone(in.Apps)
				in.Apps[0].CustomDomains = []CustomDomainInput{{Domain: domain, ID: "d1"}}
				raw, err := RenderSnapshot(in)
				if err != nil {
					t.Fatalf("RenderSnapshot with a %s-character domain: %v", length, err)
				}
				route, _ := domainResourceNames(domain)
				found := map[string]bool{}
				for _, o := range decodeSnapshot(t, raw).Objects {
					if o.Manifest["kind"] != "IngressRoute" {
						continue
					}
					name := o.Manifest["metadata"].(map[string]any)["name"].(string)
					found[name] = true
					if len(name) > 54 {
						t.Errorf("IngressRoute %s has %d characters; the cell names it per root, which leaves at most 54", name, len(name))
					}
				}
				if !found[route] {
					t.Errorf("the snapshot has no domain IngressRoute %s", route)
				}
				if strings.HasPrefix(modality, "canary") && !found[route+"-canary"] {
					t.Errorf("the snapshot has no weighted copy %s-canary of the domain route", route)
				}
			})
		}
	}
}

// The snapshot of a removal holds no unit and no object, and says so with empty lists: the
// cell reads null roots as a malformed snapshot, not as an empty revision.
func TestTheEmptySnapshotHoldsEmptyLists(t *testing.T) {
	var got map[string]json.RawMessage
	if err := json.Unmarshal(EmptySnapshot(), &got); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"roots", "objects"} {
		if string(got[field]) != "[]" {
			t.Errorf("%s is %s, want []", field, got[field])
		}
	}
	if string(got["schemaVersion"]) != fmt.Sprint(SnapshotSchemaVersion) {
		t.Errorf("schemaVersion is %s, want %d", got["schemaVersion"], SnapshotSchemaVersion)
	}
}
