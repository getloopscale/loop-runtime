// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The objects below have the shape the API renders into a snapshot
// (api/internal/manifests/testdata/cell-snapshot/direct-manual.json): every object in the
// environment's namespace with its environment label, a Deployment that names its image by
// digest and its build, and an IngressRoute per host.

const (
	testImage       = "registry.example/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testOtherImage  = "registry.example/app@sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	sourceNamespace = "loop-runtime-tn-a-shop-source"
	targetNamespace = "loop-runtime-tn-a-shop-target"
)

func objectMeta(name, namespace, environment string, annotations map[string]any) map[string]any {
	meta := map[string]any{
		"name": name, "namespace": namespace,
		"labels": map[string]any{"runtime.getloopscale.com/environment": environment, "app": "shop-app"},
	}
	if annotations != nil {
		meta["annotations"] = annotations
	}
	return meta
}

func deploymentObject(namespace, environment, image, build string) map[string]any {
	return map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": objectMeta("shop-app", namespace, environment, map[string]any{"runtime.getloopscale.com/build-id": build}),
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "app", "image": image}},
		}}},
	}
}

func routeObject(name, namespace, environment, host string, domain bool) map[string]any {
	var annotations map[string]any
	if domain {
		annotations = map[string]any{"runtime.getloopscale.com/custom-domain": host}
	}
	return map[string]any{
		"apiVersion": "traefik.io/v1alpha1", "kind": "IngressRoute",
		"metadata": objectMeta(name, namespace, environment, annotations),
		"spec": map[string]any{"routes": []any{map[string]any{
			"kind": "Rule", "match": "Host(`" + host + "`)",
			"services": []any{map[string]any{"name": "shop-app", "port": 8080}},
		}}},
	}
}

func certificateObject(namespace, environment, domain string) map[string]any {
	return map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": objectMeta("tls-"+strings.ReplaceAll(domain, ".", "-"), namespace, environment,
			map[string]any{"runtime.getloopscale.com/custom-domain": domain}),
		"spec": map[string]any{"dnsNames": []any{domain}},
	}
}

func snapshotOf(t *testing.T, objects ...map[string]any) []byte {
	t.Helper()
	wrapped := make([]any, 0, len(objects))
	for _, o := range objects {
		wrapped = append(wrapped, map[string]any{"root": "shop-app-routes", "manifest": o})
	}
	raw, err := json.Marshal(map[string]any{"schemaVersion": 1, "roots": []any{}, "objects": wrapped})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func renderOf(t *testing.T, objects ...map[string]any) Render {
	t.Helper()
	render, err := DecodeRender(snapshotOf(t, objects...))
	if err != nil {
		t.Fatalf("DecodeRender: %v", err)
	}
	return render
}

func sourceRender(t *testing.T) Render {
	return renderOf(t,
		deploymentObject(sourceNamespace, "source", testImage, "build-1"),
		routeObject("shop-app", sourceNamespace, "source", "tn-a-shop-app-source.apps.example.com", false))
}

func TestDecodeRender_ReadsWhatTheRevisionAsksTheCellToRun(t *testing.T) {
	got := renderOf(t,
		deploymentObject(sourceNamespace, "source", testImage, "build-1"),
		routeObject("shop-app", sourceNamespace, "source", "tn-a-shop-app-source.apps.example.com", false),
		routeObject("cd-app-example-org", sourceNamespace, "source", "app.example.org", true))

	want := Render{
		Namespaces:    []string{sourceNamespace},
		Environments:  []string{"source"},
		Hosts:         []string{"app.example.org", "tn-a-shop-app-source.apps.example.com"},
		Images:        []string{testImage},
		BuildIDs:      []string{"build-1"},
		CustomDomains: []string{"app.example.org"},
	}
	if !renderEqual(got, want) {
		t.Fatalf("DecodeRender = %+v, want %+v", got, want)
	}
}

func TestDecodeRender_ReadsTheAPIsOwnSnapshot(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "api", "internal", "manifests", "testdata", "cell-snapshot", "direct-manual.json"))
	if err != nil {
		t.Fatalf("read the API's snapshot fixture: %v", err)
	}
	got, err := DecodeRender(raw)
	if err != nil {
		t.Fatalf("DecodeRender: %v", err)
	}
	if !slices.Equal(got.CustomDomains, []string{"api.example.org"}) || !slices.Contains(got.Hosts, "api.example.org") {
		t.Fatalf("the custom domain of the fixture is not read: %+v", got)
	}
	if len(got.Images) != 1 || !strings.Contains(got.Images[0], "@sha256:") {
		t.Fatalf("the image of the fixture is not read: %+v", got.Images)
	}
	if !slices.Equal(got.Namespaces, []string{"loop-runtime-tenant-a-shop-direct-manual"}) {
		t.Fatalf("the namespace of the fixture is not read: %+v", got.Namespaces)
	}
}

func TestDecodeRender_RefusesWhatIsNotASnapshot(t *testing.T) {
	for name, raw := range map[string]string{
		"not JSON":               "release",
		"no schema version":      `{"objects":[{"root":"r","manifest":{"kind":"Deployment"}}]}`,
		"no objects":             `{"schemaVersion":1,"roots":[],"objects":[]}`,
		"a manifest-less object": `{"schemaVersion":1,"objects":[{"root":"r"}]}`,
	} {
		if _, err := DecodeRender([]byte(raw)); err == nil {
			t.Errorf("%s: DecodeRender accepted %s", name, raw)
		}
	}
}

func environmentReleaseJSON(t *testing.T, revision, observed int64, ready string, snapshot []byte) string {
	t.Helper()
	release := map[string]any{
		"kind":     "EnvironmentRelease",
		"metadata": map[string]any{"name": "release", "generation": 3},
		"spec":     map[string]any{"revision": revision, "snapshot": base64.StdEncoding.EncodeToString(snapshot)},
		"status": map[string]any{
			"observedRevision": observed, "observedGeneration": 3,
			"conditions": []any{map[string]any{"type": "Ready", "status": ready}},
		},
	}
	raw, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestParseDeliveredRelease_ReadsTheRevisionAndItsRender(t *testing.T) {
	snapshot := snapshotOf(t, deploymentObject(targetNamespace, "target", testImage, "build-1"))

	got, err := ParseDeliveredRelease(environmentReleaseJSON(t, 2, 2, "True", snapshot))

	if err != nil {
		t.Fatalf("ParseDeliveredRelease: %v", err)
	}
	if got.Revision != 2 || got.ObservedRevision != 2 || !got.Ready || !got.Settled() {
		t.Fatalf("ParseDeliveredRelease = %+v, want revision 2 observed and Ready", got)
	}
	if !slices.Equal(got.Render.Images, []string{testImage}) {
		t.Fatalf("the render is not the snapshot's: %+v", got.Render)
	}
}

func TestDeliveredRelease_IsNotSettledBeforeTheOperatorObservedItsRevision(t *testing.T) {
	snapshot := snapshotOf(t, deploymentObject(targetNamespace, "target", testImage, "build-1"))
	for name, raw := range map[string]string{
		"an older revision observed": environmentReleaseJSON(t, 3, 2, "True", snapshot),
		"not Ready":                  environmentReleaseJSON(t, 3, 3, "False", snapshot),
		"an older generation observed": strings.Replace(environmentReleaseJSON(t, 3, 3, "True", snapshot),
			`"observedGeneration":3`, `"observedGeneration":2`, 1),
	} {
		got, err := ParseDeliveredRelease(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Settled() {
			t.Errorf("%s: %+v is settled", name, got)
		}
	}
}

func TestParseDeliveredRelease_RefusesAnythingElse(t *testing.T) {
	valid := environmentReleaseJSON(t, 1, 1, "True", snapshotOf(t, deploymentObject(targetNamespace, "target", testImage, "build-1")))
	if _, err := ParseDeliveredRelease(valid); err != nil {
		t.Fatalf("the release the cases start from is refused: %v", err)
	}
	for name, raw := range map[string]string{
		"not JSON":          "nope",
		"another kind":      strings.Replace(valid, `"kind":"EnvironmentRelease"`, `"kind":"EnvironmentRegistration"`, 1),
		"no revision":       strings.Replace(valid, `"revision":1`, `"revision":0`, 1),
		"a broken snapshot": environmentReleaseJSON(t, 1, 1, "True", []byte("not a snapshot")),
	} {
		if _, err := ParseDeliveredRelease(raw); err == nil {
			t.Errorf("%s: ParseDeliveredRelease accepted it", name)
		}
	}
}

func TestReadDeliveredRelease_ReadsTheEnvironmentsOneRelease(t *testing.T) {
	snapshot := snapshotOf(t, deploymentObject(targetNamespace, "target", testImage, "build-1"))
	var asked []string
	kubectl := func(_ context.Context, args ...string) (string, error) {
		asked = args
		return environmentReleaseJSON(t, 1, 1, "True", snapshot), nil
	}

	got, err := ReadDeliveredRelease(context.Background(), kubectl, "cell-1", targetNamespace)

	if err != nil {
		t.Fatalf("ReadDeliveredRelease: %v", err)
	}
	want := []string{"--context", "cell-1", "-n", targetNamespace, "get", "environmentreleases.runtime.getloopscale.com", "release", "-o", "json"}
	if !slices.Equal(asked, want) {
		t.Fatalf("kubectl %v, want %v", asked, want)
	}
	if got.Revision != 1 {
		t.Fatalf("ReadDeliveredRelease = %+v", got)
	}
}

func TestReadDeliveredRelease_FailsWhenTheCellCannotBeRead(t *testing.T) {
	kubectl := func(context.Context, ...string) (string, error) { return "", errors.New("NotFound") }
	if _, err := ReadDeliveredRelease(context.Background(), kubectl, "cell-1", targetNamespace); err == nil {
		t.Fatal("a release the cell did not answer was read")
	}
}

func TestPromotedRenderProblems_AcceptsTheTargetsOwnRenderOfTheSameBuild(t *testing.T) {
	target := renderOf(t,
		deploymentObject(targetNamespace, "target", testImage, "build-1"),
		routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false))

	if problems := PromotedRenderProblems(sourceRender(t), target, targetNamespace, "target"); len(problems) > 0 {
		t.Fatalf("the target's render was refused: %v", problems)
	}
}

func TestPromotedRenderProblems_NamesEveryPartOfTheSourceTheTargetCarries(t *testing.T) {
	source := sourceRender(t)
	cases := map[string]Render{
		"the source's namespace": renderOf(t,
			deploymentObject(sourceNamespace, "target", testImage, "build-1"),
			routeObject("shop-app", sourceNamespace, "target", "tn-a-shop-app-target.apps.example.com", false)),
		"the source's environment label": renderOf(t,
			deploymentObject(targetNamespace, "source", testImage, "build-1"),
			routeObject("shop-app", targetNamespace, "source", "tn-a-shop-app-target.apps.example.com", false)),
		"the source's host": renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-1"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-source.apps.example.com", false)),
		"another image": renderOf(t,
			deploymentObject(targetNamespace, "target", testOtherImage, "build-1"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false)),
		"another build": renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-2"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false)),
		"no route": renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-1")),
	}
	for name, target := range cases {
		if problems := PromotedRenderProblems(source, target, targetNamespace, "target"); len(problems) == 0 {
			t.Errorf("%s: a target render with %s was accepted", name, name)
		}
	}
}

func TestPromotedRenderProblems_RefusesTheSourcesCustomDomainOnTheTarget(t *testing.T) {
	source := renderOf(t,
		deploymentObject(sourceNamespace, "source", testImage, "build-1"),
		routeObject("shop-app", sourceNamespace, "source", "tn-a-shop-app-source.apps.example.com", false),
		routeObject("cd-app-example-org", sourceNamespace, "source", "app.example.org", true))
	// The certificate alone: a route of the domain would be refused as the source's host.
	target := renderOf(t,
		deploymentObject(targetNamespace, "target", testImage, "build-1"),
		routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
		certificateObject(targetNamespace, "target", "app.example.org"))

	if problems := PromotedRenderProblems(source, target, targetNamespace, "target"); len(problems) == 0 {
		t.Fatal("the source's custom domain on the target was accepted")
	}
}

func TestPromotedRenderProblems_RefusesASourceWithoutAnImage(t *testing.T) {
	// Neither side runs anything, so every other comparison holds: only the source's
	// emptiness tells this promote proves nothing.
	source := renderOf(t, routeObject("shop-app", sourceNamespace, "source", "tn-a-shop-app-source.apps.example.com", false))
	target := renderOf(t, routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false))
	if problems := PromotedRenderProblems(source, target, targetNamespace, "target"); len(problems) == 0 {
		t.Fatal("a promote compared with a source that runs no image was accepted")
	}
}

const testDomain = "staging-validate.usetheo.dev"

func withDomain(t *testing.T) Render {
	return renderOf(t,
		deploymentObject(targetNamespace, "target", testImage, "build-1"),
		routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
		routeObject("cd-staging-validate-usetheo-dev", targetNamespace, "target", testDomain, true))
}

func withoutDomain(t *testing.T) Render {
	return renderOf(t,
		deploymentObject(targetNamespace, "target", testImage, "build-1"),
		routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false))
}

func TestDomainRenderProblems_AcceptsADomainAddedAndRemovedOverTheSameRelease(t *testing.T) {
	if problems := DomainRenderProblems(withoutDomain(t), withDomain(t), testDomain, true); len(problems) > 0 {
		t.Fatalf("the domain's revision was refused: %v", problems)
	}
	if problems := DomainRenderProblems(withDomain(t), withoutDomain(t), testDomain, false); len(problems) > 0 {
		t.Fatalf("the removal's revision was refused: %v", problems)
	}
}

func TestDomainRenderProblems_NamesWhatADomainChangeMustNotTouch(t *testing.T) {
	before := withoutDomain(t)
	cases := map[string]struct {
		after    Render
		attached bool
	}{
		"the domain missing after it was added": {withoutDomain(t), true},
		"the domain left after it was removed":  {withDomain(t), false},
		"another image": {renderOf(t,
			deploymentObject(targetNamespace, "target", testOtherImage, "build-1"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
			routeObject("cd-staging-validate-usetheo-dev", targetNamespace, "target", testDomain, true)), true},
		"another build": {renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-2"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
			routeObject("cd-staging-validate-usetheo-dev", targetNamespace, "target", testDomain, true)), true},
		"the platform host gone": {renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-1"),
			routeObject("cd-staging-validate-usetheo-dev", targetNamespace, "target", testDomain, true)), true},
		"the objects moved": {renderOf(t,
			deploymentObject(sourceNamespace, "target", testImage, "build-1"),
			routeObject("shop-app", sourceNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
			routeObject("cd-staging-validate-usetheo-dev", sourceNamespace, "target", testDomain, true)), true},
		"the domain marked but not routed": {renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-1"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
			certificateObject(targetNamespace, "target", testDomain)), true},
		"a route of the domain left after it was removed": {renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-1"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
			routeObject("cd-staging-validate-usetheo-dev", targetNamespace, "target", testDomain, false)), false},
		"a mark of the domain left after it was removed": {renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-1"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
			certificateObject(targetNamespace, "target", testDomain)), false},
		"a domain route without the annotation": {renderOf(t,
			deploymentObject(targetNamespace, "target", testImage, "build-1"),
			routeObject("shop-app", targetNamespace, "target", "tn-a-shop-app-target.apps.example.com", false),
			routeObject("cd-staging-validate-usetheo-dev", targetNamespace, "target", testDomain, false)), true},
	}
	for name, c := range cases {
		if problems := DomainRenderProblems(before, c.after, testDomain, c.attached); len(problems) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDeploymentUIDs_ReadsEveryDeploymentOfTheList(t *testing.T) {
	got, err := DeploymentUIDs(`{"kind":"List","items":[{"metadata":{"name":"b","uid":"uid-2"}},{"metadata":{"name":"a","uid":"uid-1"}}]}`)
	if err != nil {
		t.Fatalf("DeploymentUIDs: %v", err)
	}
	if !slices.Equal(got, []string{"uid-1", "uid-2"}) {
		t.Fatalf("DeploymentUIDs = %v, want [uid-1 uid-2]", got)
	}
}

func TestDeploymentUIDs_RefusesAnAnswerWithoutDeployments(t *testing.T) {
	for name, raw := range map[string]string{
		"not JSON":                "nope",
		"not a list":              `{"kind":"Deployment","metadata":{"uid":"u"}}`,
		"an empty list":           `{"kind":"List","items":[]}`,
		"an object without a UID": `{"kind":"List","items":[{"metadata":{"name":"a"}}]}`,
	} {
		if _, err := DeploymentUIDs(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNamespaceExists_TellsAGoneNamespaceFromOneThatCouldNotBeRead(t *testing.T) {
	answers := map[string]struct {
		out    string
		err    error
		exists bool
		fails  bool
	}{
		"there":           {out: `{"kind":"Namespace","metadata":{"name":"ns"},"status":{"phase":"Active"}}`, exists: true},
		"terminating":     {out: `{"kind":"Namespace","metadata":{"name":"ns"},"status":{"phase":"Terminating"}}`, exists: true},
		"gone":            {out: "  \n"},
		"cell not read":   {err: errors.New("connection refused"), fails: true},
		"not JSON":        {out: "garbage", fails: true},
		"not a namespace": {out: `{"kind":"Status","status":"Failure"}`, fails: true},
	}
	for name, a := range answers {
		var asked []string
		kubectl := func(_ context.Context, args ...string) (string, error) {
			asked = args
			return a.out, a.err
		}
		exists, err := NamespaceExists(context.Background(), kubectl, "cell-1", "ns")
		if a.fails {
			if err == nil {
				t.Errorf("%s: no error", name)
			}
			continue
		}
		if err != nil || exists != a.exists {
			t.Errorf("%s: NamespaceExists = %v, %v; want %v", name, exists, err, a.exists)
		}
		if !slices.Contains(asked, "--ignore-not-found") {
			t.Errorf("%s: kubectl %v does not tell a gone namespace from an error", name, asked)
		}
	}
}

func renderEqual(a, b Render) bool {
	return slices.Equal(a.Namespaces, b.Namespaces) && slices.Equal(a.Environments, b.Environments) &&
		slices.Equal(a.Hosts, b.Hosts) && slices.Equal(a.Images, b.Images) &&
		slices.Equal(a.BuildIDs, b.BuildIDs) && slices.Equal(a.CustomDomains, b.CustomDomains)
}

// engineServer answers the engine calls the journey makes and records each request.
type engineServer struct {
	t        *testing.T
	requests []string
	bodies   []map[string]any
	answer   string
}

func (s *engineServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	s.bodies = append(s.bodies, body)
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, s.answer)
}

func testEngine(t *testing.T, answer string) (*Engine, *engineServer) {
	t.Helper()
	server := &engineServer{t: t, answer: answer}
	ts := httptest.NewServer(server)
	t.Cleanup(ts.Close)
	return NewEngine(Env{CloudBaseURL: ts.URL, HTTPClient: ts.Client()}, "token-1"), server
}

func TestCreateEnvironment_NamesTheEnvironmentAndItsProject(t *testing.T) {
	engine, server := testEngine(t, `{"name":"target","project":"shop","status":"active"}`)

	if err := engine.CreateEnvironment(context.Background(), "shop", "target"); err != nil {
		t.Fatalf("CreateEnvironment: %v", err)
	}
	if !slices.Equal(server.requests, []string{"POST /engine/api/v1/environments"}) {
		t.Fatalf("requests %v", server.requests)
	}
	if server.bodies[0]["name"] != "target" || server.bodies[0]["project"] != "shop" {
		t.Fatalf("body %v", server.bodies[0])
	}
}

func TestOpenPreview_AsksForThePullRequestOfTheUploadedSource(t *testing.T) {
	engine, server := testEngine(t, `{"id":"pv-1","pr_number":7,"branch":"journey","commit_sha":"src-1","status":"creating"}`)

	got, err := engine.OpenPreview(context.Background(), "shop", 7, "journey", "src-1")

	if err != nil {
		t.Fatalf("OpenPreview: %v", err)
	}
	if got.ID != "pv-1" || got.PRNumber != 7 {
		t.Fatalf("OpenPreview = %+v", got)
	}
	if !slices.Equal(server.requests, []string{"POST /engine/api/v1/projects/shop/previews"}) {
		t.Fatalf("requests %v", server.requests)
	}
	body := server.bodies[0]
	if body["pr_number"] != float64(7) || body["branch"] != "journey" || body["commit_sha"] != "src-1" {
		t.Fatalf("body %v", body)
	}
}

func TestOpenPreview_RefusesAnAnswerWithoutAnID(t *testing.T) {
	engine, _ := testEngine(t, `{"status":"creating"}`)
	if _, err := engine.OpenPreview(context.Background(), "shop", 7, "journey", "src-1"); err == nil {
		t.Fatal("a preview without an id was opened")
	}
}

func TestClosePreview_DeletesThePreviewOfTheProject(t *testing.T) {
	engine, server := testEngine(t, `{"id":"pv-1","status":"deleting"}`)

	if err := engine.ClosePreview(context.Background(), "shop", "pv-1"); err != nil {
		t.Fatalf("ClosePreview: %v", err)
	}
	if !slices.Equal(server.requests, []string{"DELETE /engine/api/v1/projects/shop/previews/pv-1"}) {
		t.Fatalf("requests %v", server.requests)
	}
}

func TestReleaseStatus_ReadsTheStatusThroughTheAdminInspection(t *testing.T) {
	var gotPath, gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.Method+" "+r.URL.Path, r.Header.Get("X-Service-Auth")
		_, _ = io.WriteString(w, `{"release_id":"rel-1","status":"SUPERSEDED"}`)
	}))
	defer ts.Close()

	status, err := ReleaseStatus(context.Background(), ts.Client(), ts.URL+"/", "operator-secret", "rel-1")

	if err != nil {
		t.Fatalf("ReleaseStatus: %v", err)
	}
	if status != "SUPERSEDED" || gotPath != "GET /api/v1/admin/releases/rel-1/inspect" || gotAuth != "operator-secret" {
		t.Fatalf("ReleaseStatus = %q after %s with %q", status, gotPath, gotAuth)
	}
}

func TestReleaseStatus_FailsWithoutTheSecretInTheError(t *testing.T) {
	for name, answer := range map[string]struct {
		code int
		body string
	}{
		"a refusal":               {http.StatusNotFound, `{"code":"RELEASE_NOT_FOUND","echo":"operator-secret"}`},
		"a refusal with a status": {http.StatusInternalServerError, `{"release_id":"rel-1","status":"ACTIVE"}`},
		"no status":               {http.StatusOK, `{"release_id":"rel-1"}`},
		"not JSON":                {http.StatusOK, `release`},
		"another release":         {http.StatusOK, `{"release_id":"rel-2","status":"ACTIVE"}`},
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(answer.code)
			_, _ = io.WriteString(w, answer.body)
		}))
		_, err := ReleaseStatus(context.Background(), ts.Client(), ts.URL, "operator-secret", "rel-1")
		ts.Close()
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if strings.Contains(err.Error(), "operator-secret") {
			t.Errorf("%s: the error names the secret: %v", name, err)
		}
	}
}

func TestTeam_ReadsTheTeamOfTheTokenBeforeAnyProject(t *testing.T) {
	engine, server := testEngine(t, `{"plan":"free","team":"tn-new","usage":{}}`)

	team, err := engine.Team(context.Background())

	if err != nil || team != "tn-new" {
		t.Fatalf("Team = %q, %v", team, err)
	}
	if !slices.Equal(server.requests, []string{"GET /engine/api/v1/billing"}) {
		t.Fatalf("requests %v", server.requests)
	}
}

func TestTeam_RefusesAnAnswerWithoutATeam(t *testing.T) {
	engine, _ := testEngine(t, `{"plan":"free","usage":{}}`)
	if _, err := engine.Team(context.Background()); err == nil {
		t.Fatal("an answer without a team was read as one")
	}
}

func TestDeliveryDomainFromEnv_ReadsTheJourneysOwnDomain(t *testing.T) {
	t.Setenv(RollbackDomainEnv, "staging-rollback.usetheo.dev")
	t.Setenv(RollbackVerifyRecordEnv, "_loopscale-verify.staging-rollback.staging")
	t.Setenv(VerifyZoneEnv, "getloopscale.com")
	t.Setenv(DNSTokenFileEnv, "/etc/token")
	t.Setenv(CustomDomainEnv, "staging-validate.usetheo.dev")

	got, err := DeliveryDomainFromEnv()

	want := CustomDomainSetup{Domain: "staging-rollback.usetheo.dev", Zone: "getloopscale.com",
		Record: "_loopscale-verify.staging-rollback.staging", TokenFile: "/etc/token"}
	if err != nil || got != want {
		t.Fatalf("DeliveryDomainFromEnv = %+v, %v", got, err)
	}
}

func TestDeliveryDomainFromEnv_NamesEveryVariableThatIsNotSet(t *testing.T) {
	for _, name := range []string{RollbackDomainEnv, RollbackVerifyRecordEnv, VerifyZoneEnv, DNSTokenFileEnv} {
		t.Setenv(name, "")
	}
	t.Setenv(RollbackDomainEnv, "staging-rollback.usetheo.dev")

	_, err := DeliveryDomainFromEnv()

	if err == nil {
		t.Fatal("no error with three variables unset")
	}
	for _, name := range []string{RollbackVerifyRecordEnv, VerifyZoneEnv, DNSTokenFileEnv} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error does not name %s: %v", name, err)
		}
	}
	if strings.Contains(err.Error(), RollbackDomainEnv+",") || strings.HasSuffix(err.Error(), RollbackDomainEnv) {
		t.Errorf("the error names %s, which is set: %v", RollbackDomainEnv, err)
	}
}
